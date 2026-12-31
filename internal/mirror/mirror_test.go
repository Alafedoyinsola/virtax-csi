package mirror_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/Alafedoyinsola/virtax-csi/internal/fake"
	"github.com/Alafedoyinsola/virtax-csi/internal/mirror"
)

// These lines were printed by the DRBD 8.4.11 of Ubuntu 24.04.
const proc = `version: 8.4.11 (api:1/proto:86-101)
srcversion: 211FB288A383ED945B83420
 1: cs:Connected ro:Primary/Secondary ds:UpToDate/UpToDate C r-----
    ns:1048508 nr:0 dw:1048508 dr:1328 al:36 bm:0 lo:0 pe:0 ua:0 ap:0 ep:1 wo:f oos:0
 2: cs:WFConnection ro:Primary/Unknown ds:UpToDate/DUnknown C s-----
    ns:0 nr:0 dw:0 dr:0 al:0 bm:0 lo:0 pe:0 ua:0 ap:1 ep:1 wo:f oos:0
 3: cs:Unconfigured
12: cs:StandAlone ro:Secondary/Unknown ds:Diskless/DUnknown   r-----
    ns:0 nr:0 dw:0 dr:0 al:0 bm:0 lo:0 pe:0 ua:0 ap:0 ep:1 wo:f oos:0
`

func TestTheKernelsWords(t *testing.T) {
	for number, wanted := range map[int64]string{
		1: "Connected Primary UpToDate/UpToDate", 2: "WFConnection Primary UpToDate/DUnknown, writes held", 3: "down",
		4: "down", 12: "StandAlone Secondary Diskless/DUnknown",
	} {
		if got := mirror.Parse(proc, number).String(); got != wanted {
			t.Errorf("%d: %q", number, got)
		}
	}
	if !mirror.Parse(proc, 1).Whole() || mirror.Parse(proc, 2).Linked() {
		t.Error("the link is misread")
	}
}

func TestOnlyAHalfThatWasNeverJoinedIsNew(t *testing.T) {
	if !mirror.NeverUsed.MatchString("uuid {\n    0x0000000000000004; 0x0000000000000000;") {
		t.Error("a new one is not known")
	}
	if mirror.NeverUsed.MatchString("uuid {\n    0x9A5C1B7F6E0D0004; 0x0000000000000004;") {
		t.Error("a used one is taken for new")
	}
}

func made(name, primary, alone string, lost int64) *mirror.Mirror {
	return &mirror.Mirror{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       mirror.Spec{Size: 1 << 30, Number: 3, Halves: []mirror.Half{{Node: "node-1", Disk: "dsk_1"}, {Node: "node-2", Disk: "dsk_2"}}},
		Status: mirror.Status{Made: true, Primary: primary, Alone: alone, Halves: map[string]mirror.Seen{
			"node-1": {Address: "10.0.0.1", Blank: true}, "node-2": {Address: "10.0.0.2", Blank: true, Lost: lost},
		}},
	}
}

func TestEachNodeConfiguresItsOwnDisk(t *testing.T) {
	text := mirror.Configuration(made("m1", "", "", 0), "node-2", "/dev/vdc")
	for _, part := range []string{
		"resource m1 {", "fencing resource-and-stonith", "protocol C",
		"on node-1 { device /dev/drbd3 minor 3; disk /dev/null; meta-disk internal; address 10.0.0.1:7803; }",
		"on node-2 { device /dev/drbd3 minor 3; disk /dev/vdc; meta-disk internal; address 10.0.0.2:7803; }",
	} {
		if !strings.Contains(text, part) {
			t.Errorf("there is no %q in\n%s", part, text)
		}
	}
}

func TestAMirrorIsTheSameAfterKubernetes(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	store, m := mirror.Kube{Client: client}, made("m1", "node-1", "node-2", 7)
	if _, err := store.Create(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(t.Context(), "m1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.Size != m.Spec.Size || !slices.Equal(got.Spec.Halves, m.Spec.Halves) || got.Status.Alone != "node-2" || got.Status.Halves["node-2"] != m.Status.Halves["node-2"] {
		t.Fatalf("%+v", got)
	}
}

func TestOfTwoThatClaimOneGetsIt(t *testing.T) {
	for range 50 {
		store := &fake.Mirrors{}
		store.Create(t.Context(), made("m1", "node-1", "", 0))
		answers := make(chan error, 2)
		for _, node := range []string{"node-1", "node-2"} {
			go func() {
				_, err := mirror.Change(t.Context(), store, "m1", func(m *mirror.Mirror) error { return m.Claim(node) })
				answers <- err
			}()
		}
		one, two := <-answers, <-answers
		if (one == nil) == (two == nil) || !errors.Is(errors.Join(one, two), mirror.ErrOutOfDate) {
			t.Fatal(one, two)
		}
	}
}

type still struct{ mirror.Kernel }

func (still) State(int64) (mirror.State, error) {
	return mirror.State{Up: true, Link: "WFConnection", Role: "Primary", Disk: "UpToDate", PeerDisk: "DUnknown", Held: true}, nil
}

func TestTheHelperAsksTheAgent(t *testing.T) {
	directory, store := t.TempDir(), &fake.Mirrors{}
	store.Create(t.Context(), made("mine", "node-1", "", 0))
	store.Create(t.Context(), made("theirs", "node-1", "node-2", 0))
	agent := &mirror.Agent{Node: "node-1", Store: store, Kernel: still{}}
	ctx, stop := context.WithCancel(t.Context())
	served := make(chan error, 1)
	// The helper may be there first: then it waits.
	go func() {
		time.Sleep(200 * time.Millisecond)
		served <- agent.Answer(ctx, directory)
	}()
	for name, wanted := range map[string]int{"mine": 4, "theirs": 1} {
		if got := mirror.Help(directory, []string{"fence-peer", name}, 10*time.Second); got != wanted {
			t.Errorf("%s: %d", name, got)
		}
	}
	if got := mirror.Help(directory, []string{"fence-peer", "unknown"}, time.Second); got != 1 {
		t.Errorf("unknown: %d", got)
	}
	if got := mirror.Help(filepath.Join(directory, "nowhere"), []string{"after-resync-target", "mine"}, time.Second); got != 0 {
		t.Errorf("another event: %d", got)
	}
	stop()
	if err := <-served; err != nil {
		t.Error(err)
	}
}

type cluster struct {
	*mirror.Takeover
	t     *testing.T
	kube  *kubefake.Clientset
	store *fake.Mirrors
	now   time.Time
}

func using(name, node string, claims ...string) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: "uid"}, Spec: corev1.PodSpec{NodeName: node}}
	for _, claim := range claims {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: claim, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
		}})
	}
	return pod
}

func newCluster(t *testing.T, mirrors []*mirror.Mirror, pods ...*corev1.Pod) *cluster {
	quiet(t)
	c := &cluster{t: t, kube: kubefake.NewClientset(), store: &fake.Mirrors{}, now: time.Unix(1_800_000_000, 0)}
	c.Takeover = &mirror.Takeover{Kube: c.kube, Store: c.store, Driver: "csi", After: 5 * time.Second, Now: func() time.Time { return c.now }}
	for _, name := range []string{"node-1", "node-2", "node-3"} {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if name == "node-1" {
			node.Status.VolumesInUse = []corev1.UniqueVolumeName{"kubernetes.io/csi/csi^dsk_9"}
			for _, m := range mirrors {
				node.Status.VolumesInUse = append(node.Status.VolumesInUse, corev1.UniqueVolumeName("kubernetes.io/csi/csi^"+m.ID()))
			}
		}
		c.kube.CoreV1().Nodes().Create(t.Context(), node, metav1.CreateOptions{})
	}
	for _, m := range mirrors {
		c.store.Create(t.Context(), m)
		c.kube.CoreV1().PersistentVolumes().Create(t.Context(), &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-" + m.Name},
			Spec: corev1.PersistentVolumeSpec{
				ClaimRef:               &corev1.ObjectReference{Namespace: "default", Name: m.Name},
				PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "csi", VolumeHandle: m.ID()}},
			},
		}, metav1.CreateOptions{})
	}
	for _, pod := range pods {
		c.kube.CoreV1().Pods("default").Create(t.Context(), pod, metav1.CreateOptions{})
	}
	return c
}

// look passes some seconds, in each of which node-2 says once more that it does not see node-1.
func (c *cluster) look(seconds int, says bool) {
	c.t.Helper()
	for range seconds {
		c.now = c.now.Add(time.Second)
		if says {
			all, _ := c.store.List(c.t.Context())
			for _, m := range all {
				seen := m.Status.Halves["node-2"]
				seen.Lost++
				m.Status.Halves["node-2"] = seen
				c.store.Update(c.t.Context(), m)
			}
		}
		if err := c.Look(c.t.Context()); err != nil {
			c.t.Fatal(err)
		}
	}
}

func (c *cluster) alone(name string) string {
	m, err := c.store.Get(c.t.Context(), name)
	if err != nil {
		c.t.Fatal(err)
	}
	return m.Status.Alone
}

func (c *cluster) pods() string {
	list, _ := c.kube.CoreV1().Pods("").List(c.t.Context(), metav1.ListOptions{})
	var names []string
	for _, one := range list.Items {
		names = append(names, one.Name)
	}
	slices.Sort(names)
	return strings.Join(names, " ")
}

func (c *cluster) node(name string) (tainted bool, uses int) {
	node, err := c.kube.CoreV1().Nodes().Get(c.t.Context(), name, metav1.GetOptions{})
	if err != nil {
		c.t.Fatal(err)
	}
	return slices.ContainsFunc(node.Spec.Taints, func(one corev1.Taint) bool { return one.Key == mirror.OutOfDate }), len(node.Status.VolumesInUse)
}

func TestASilentNodesVolumeGoesOnAtTheOther(t *testing.T) {
	c := newCluster(t, []*mirror.Mirror{made("m1", "node-1", "", 0)},
		using("db", "node-1", "m1"), using("plain", "node-1", "other"), using("both", "node-3", "m1"), using("none", "node-1"))
	c.look(4, true)
	if got := c.alone("m1"); got != "" || c.pods() != "both db none plain" {
		t.Fatalf("too soon: %q, %s", got, c.pods())
	}
	c.look(3, true)
	if got := c.alone("m1"); got != "node-2" {
		t.Fatalf("%q has it", got)
	}
	if got := c.pods(); got != "both none plain" {
		t.Fatalf("left are: %s", got)
	}
	if tainted, uses := c.node("node-1"); !tainted || uses != 1 {
		t.Fatalf("node-1: tainted %t, uses %d", tainted, uses)
	}
	if tainted, _ := c.node("node-2"); tainted {
		t.Fatal("node-2 is tainted")
	}
	mirror.Change(t.Context(), c.store, "m1", func(m *mirror.Mirror) error { m.Status.Alone = ""; m.Status.Primary = ""; return nil })
	c.look(1, false)
	if tainted, _ := c.node("node-1"); tainted {
		t.Fatal("node-1 keeps its taint")
	}
}

func TestAPodWithAnotherVolumeStays(t *testing.T) {
	c := newCluster(t, []*mirror.Mirror{made("m1", "node-1", "", 0)}, using("db", "node-1", "m1", "plain"))
	c.look(8, true)
	if c.alone("m1") != "node-2" || c.pods() != "db" {
		t.Fatalf("%s, %s", c.alone("m1"), c.pods())
	}
	if _, uses := c.node("node-1"); uses != 2 {
		t.Fatal("Kubernetes was told that the volume is free")
	}
}

func TestOneWordIsNotEnough(t *testing.T) {
	c := newCluster(t, []*mirror.Mirror{made("m1", "node-1", "", 1)}, using("db", "node-1", "m1"))
	c.look(20, false) // node-2 died too, right after it had said that it does not see node-1
	if c.alone("m1") != "" || c.pods() != "db" {
		t.Fatalf("%q, %s", c.alone("m1"), c.pods())
	}
}

func TestTheNodesThatKeepHalves(t *testing.T) {
	kube := kubefake.NewClientset()
	for name, keys := range map[string][]string{"node-1": {"node", "mirrors"}, "node-2": {"node"}} {
		kube.StorageV1().CSINodes().Create(t.Context(), &storagev1.CSINode{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: storagev1.CSINodeSpec{
			Drivers: []storagev1.CSINodeDriver{{Name: "other", NodeID: name, TopologyKeys: []string{"mirrors"}}, {Name: "csi", NodeID: name, TopologyKeys: keys}},
		}}, metav1.CreateOptions{})
	}
	if got, err := mirror.Able(t.Context(), kube, "csi", "mirrors"); err != nil || !slices.Equal(got, []string{"node-1"}) {
		t.Fatal(got, err)
	}
}
