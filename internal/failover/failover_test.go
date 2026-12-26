package failover

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Alafedoyinsola/virtax-csi/internal/pb/cluster"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/machine"
)

const (
	running    = machine.Phase_PHASE_RUNNING
	stopped    = machine.Phase_PHASE_STOPPED
	hibernated = machine.Phase_PHASE_HIBERNATED
)

type volumes struct {
	machines []*cluster.Placed
	fenced   int
	fails    error
	onFence  func()
}

func (v *volumes) Machines(context.Context) ([]*cluster.Placed, error) { return v.machines, nil }

func (v *volumes) Fence(_ context.Context, from *cluster.Placed) (*cluster.Placed, error) {
	v.fenced++
	if v.onFence != nil {
		v.onFence()
	}
	return from, v.fails
}

type world struct {
	*volumes
	t     *testing.T
	kube  *fake.Clientset
	watch *Watcher
	now   time.Time
}

func pod(name, node string, tolerations ...corev1.Toleration) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: "uid"},
		Spec:       corev1.PodSpec{NodeName: node, Tolerations: tolerations},
	}
}

func start(t *testing.T) *world {
	w := &world{t: t, now: time.Unix(1_800_000_000, 0), volumes: &volumes{machines: []*cluster.Placed{
		{Id: "mch_1", Name: "node-1", Phase: running, Wanted: running},
		{Id: "mch_2", Name: "node-2", Phase: running, Wanted: running},
	}}}
	w.kube = fake.NewClientset(
		pod("db", "node-1"), pod("other", "node-2"),
		pod("daemon", "node-1", corev1.Toleration{Operator: corev1.TolerationOpExists}),
	)
	for _, name := range []string{"node-1", "node-2"} {
		w.kube.CoreV1().Nodes().Create(t.Context(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
		w.kube.StorageV1().CSINodes().Create(t.Context(), &storagev1.CSINode{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       storagev1.CSINodeSpec{Drivers: []storagev1.CSINodeDriver{{Name: "csi", NodeID: name}}},
		}, metav1.CreateOptions{})
	}
	w.watch = &Watcher{Kube: w.kube, Volumes: w.volumes, Driver: "csi", After: 5 * time.Second, Now: func() time.Time { return w.now }}
	return w
}

func (w *world) look(after time.Duration) error {
	w.now = w.now.Add(after)
	return w.watch.Look(w.t.Context())
}

func (w *world) tainted(name string) bool {
	node, err := w.kube.CoreV1().Nodes().Get(w.t.Context(), name, metav1.GetOptions{})
	if err != nil {
		w.t.Fatal(err)
	}
	return slices.ContainsFunc(node.Spec.Taints, func(t corev1.Taint) bool { return t.Key == corev1.TaintNodeOutOfService })
}

func (w *world) pods() []string {
	list, _ := w.kube.CoreV1().Pods("").List(w.t.Context(), metav1.ListOptions{})
	var names []string
	for _, one := range list.Items {
		names = append(names, one.Name)
	}
	slices.Sort(names)
	return names
}

func TestADeadNodesPodsAreDeletedAfterItsVolumesAreUnplugged(t *testing.T) {
	w := start(t)
	w.machines[0].Phase, w.machines[0].Wanted = stopped, stopped
	w.onFence = func() {
		if w.fenced == 1 && w.tainted("node-1") {
			t.Error("the taint came before the volumes were unplugged")
		}
	}
	w.look(0)
	if w.fenced != 0 || w.tainted("node-1") {
		t.Fatal("given up too soon")
	}
	if err := w.look(6 * time.Second); err != nil {
		t.Fatal(err)
	}
	if !w.tainted("node-1") || w.tainted("node-2") {
		t.Fatal("the wrong nodes are tainted")
	}
	if got := w.pods(); !slices.Equal(got, []string{"daemon", "other"}) {
		t.Fatal(got)
	}
}

func TestOnlyProofIsProof(t *testing.T) {
	for name, change := range map[string]func(w *world){
		"it is being stopped":           func(w *world) { w.machines[0].Wanted = stopped },
		"it is being started":           func(w *world) { w.machines[0].Phase = stopped },
		"it is hibernated":              func(w *world) { w.machines[0].Phase, w.machines[0].Wanted = hibernated, hibernated },
		"it is about to be, from sleep": func(w *world) { w.machines[0].Phase, w.machines[0].Wanted = hibernated, stopped },
		"it was removed":                func(w *world) { w.machines = w.machines[1:] },
		"two have its name": func(w *world) {
			w.machines[0].Phase, w.machines[0].Wanted = stopped, stopped
			w.machines = append(w.machines, &cluster.Placed{Id: "mch_3", Name: "node-1", Phase: running, Wanted: running})
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := start(t)
			change(w)
			for range 3 {
				if err := w.look(time.Minute); err != nil {
					t.Fatal(err)
				}
			}
			if w.fenced != 0 || w.tainted("node-1") || len(w.pods()) != 3 {
				t.Fatalf("fenced %d, tainted %v, pods %v", w.fenced, w.tainted("node-1"), w.pods())
			}
		})
	}
}

func TestAMachineThatIsStartedAgainAtOnceKeepsItsPods(t *testing.T) {
	w := start(t)
	w.machines[0].Phase, w.machines[0].Wanted = stopped, stopped
	w.look(0)
	w.machines[0].Phase, w.machines[0].Wanted = running, running
	w.look(3 * time.Second)
	w.machines[0].Phase, w.machines[0].Wanted = stopped, stopped
	w.look(3 * time.Second)
	if w.fenced != 0 || w.tainted("node-1") {
		t.Fatal("the two stops were taken for one")
	}
}

func TestKubernetesIsToldNothingWhileAVolumeMayBeWrittenTo(t *testing.T) {
	for name, change := range map[string]func(w *world){
		"unplugging fails": func(w *world) { w.fails = errors.New("no leader") },
		"somebody starts it meanwhile": func(w *world) {
			w.onFence = func() { w.machines[0].Phase, w.machines[0].Wanted = running, running }
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := start(t)
			w.machines[0].Phase, w.machines[0].Wanted = stopped, stopped
			change(w)
			w.look(0)
			if err := w.look(6 * time.Second); err == nil {
				t.Error("nothing is said of it")
			}
			if w.tainted("node-1") || len(w.pods()) != 3 {
				t.Fatal("Kubernetes was told")
			}
		})
	}
}

func TestANodeIsWelcomeAgainOnceItsNewKubeletIsReady(t *testing.T) {
	w := start(t)
	said := func(at time.Time) {
		node, _ := w.kube.CoreV1().Nodes().Get(t.Context(), "node-1", metav1.GetOptions{})
		node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastHeartbeatTime: metav1.NewTime(at)}}
		w.kube.CoreV1().Nodes().UpdateStatus(t.Context(), node, metav1.UpdateOptions{})
	}
	said(w.now) // the last words of the old one
	w.machines[0].Phase, w.machines[0].Wanted = stopped, stopped
	w.look(0)
	w.look(6 * time.Second)
	w.machines[0].Phase, w.machines[0].Wanted = running, running
	w.look(time.Second)
	if !w.tainted("node-1") {
		t.Fatal("the old kubelet's word was taken")
	}
	said(w.now.Add(time.Second))
	w.look(2 * time.Second)
	if w.tainted("node-1") {
		t.Fatal("it is still out of service")
	}
}

func TestATaintOfSomebodyElseStays(t *testing.T) {
	w := start(t)
	node, _ := w.kube.CoreV1().Nodes().Get(t.Context(), "node-1", metav1.GetOptions{})
	node.Spec.Taints = []corev1.Taint{{Key: corev1.TaintNodeOutOfService, Effect: corev1.TaintEffectNoExecute}}
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastHeartbeatTime: metav1.NewTime(w.now)}}
	w.kube.CoreV1().Nodes().Update(t.Context(), node, metav1.UpdateOptions{})
	w.look(time.Minute)
	if !w.tainted("node-1") {
		t.Fatal("it was removed")
	}
}
