package mirror

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
)

// OutOfDate is the taint of a node whose half of some mirror is out of date. No new pod goes there: it could not have the
// volume. Pods that run there are left alone.
const OutOfDate = "csi.virtax.dev/out-of-date"

// Takeover moves the pods of a mirrored volume to the other half when the node they are on is gone with its whole server.
//
// It need not know whether that node is dead. If the other half has not seen it for a while, and it has said nothing to
// Kubernetes since, then it is dead or cut off. The other half is given the claim first, and from then on the old node
// can confirm nothing any more, alive or not. Only then are its pods deleted.
type Takeover struct {
	Kube   kubernetes.Interface
	Store  Store
	Driver string
	After  time.Duration
	Every  time.Duration
	Now    func() time.Time
	lost   map[string]sighting
	clean  bool // no node has the taint
}

// sighting is when a half first said that it does not see the one in use, and how often each of them had said so by then.
type sighting struct {
	since       time.Time
	looks, used int64
}

// Run looks again and again until the context ends.
func (t *Takeover) Run(ctx context.Context) {
	t.lost, t.clean = nil, false // another one may have led since the last time
	for ctx.Err() == nil {
		if err := t.Look(ctx); err != nil && ctx.Err() == nil {
			klog.Errorf("looking after the mirrors: %v", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(t.Every):
		}
	}
}

// Look sees to every mirror once.
func (t *Takeover) Look(ctx context.Context) error {
	all, err := t.Store.List(ctx)
	if err != nil {
		return err
	}
	if t.lost == nil {
		t.lost = map[string]sighting{}
	}
	var failures []error
	old := map[string]bool{}                  // the nodes with a half that is out of date
	moving := map[string]map[string]*Mirror{} // by node, the volumes that went on elsewhere though they are published there
	for _, m := range all {
		if !m.Status.Made || m.Status.Removed {
			continue
		}
		m, err := t.decide(ctx, m)
		if err != nil {
			failures = append(failures, fmt.Errorf("the mirror %s: %w", m.Name, err))
		}
		_, other, ok := m.Half(m.Status.Alone)
		if !ok {
			continue
		}
		old[other.Node] = true
		// While the two see each other the old one still works, through the half that has everything. Unless it had to
		// give up before: then its file system is of no use any more.
		if m.Status.Primary == other.Node && (m.Status.Halves[m.Status.Alone].Lost > 0 || m.Status.Halves[other.Node].Failed) {
			if moving[other.Node] == nil {
				moving[other.Node] = map[string]*Mirror{}
			}
			moving[other.Node][m.ID()] = m
		}
	}
	// Before the pods are deleted, or their successors might be put on the same node.
	if len(old) > 0 || !t.clean {
		if err := t.taint(ctx, old); err != nil {
			return errors.Join(append(failures, err)...)
		}
		t.clean = len(old) == 0 && len(failures) == 0
	}
	for node, volumes := range moving {
		if err := t.move(ctx, node, volumes); err != nil {
			failures = append(failures, fmt.Errorf("the pods on %s: %w", node, err))
		}
	}
	return errors.Join(failures...)
}

// decide gives the claim to the half that is not in use, when the one in use says nothing.
func (t *Takeover) decide(ctx context.Context, m *Mirror) (*Mirror, error) {
	_, other, ok := m.Half(m.Status.Primary)
	looks, used := m.Status.Halves[other.Node].Lost, m.Status.Halves[m.Status.Primary].Lost
	if !ok || m.Status.Alone != "" || looks == 0 {
		delete(t.lost, m.Name)
		return m, nil
	}
	first, known := t.lost[m.Name]
	if !known || looks < first.looks || used != first.used {
		// Were the one in use alive and in touch, it would say so, and claim for itself.
		t.lost[m.Name] = sighting{since: t.Now(), looks: looks, used: used}
		return m, nil
	}
	// It has to have looked again since, or this might be the last word of a node that died.
	if t.Now().Sub(first.since) < t.After || looks < first.looks+2 {
		return m, nil
	}
	from := m.Status.Primary
	changed, err := Change(ctx, t.Store, m.Name, func(m *Mirror) error {
		if m.Status.Primary != from || m.Status.Alone != "" || m.Status.Halves[other.Node].Lost == 0 {
			return nil // somebody was faster
		}
		return m.Claim(other.Node)
	})
	if err != nil {
		return m, err
	}
	delete(t.lost, m.Name)
	if changed.Status.Alone == other.Node {
		klog.Infof("%s goes on at %s: %s has not been seen for %s", m.Name, other.Node, from, t.Now().Sub(first.since).Round(time.Second))
	}
	return changed, nil
}

func (t *Takeover) taint(ctx context.Context, old map[string]bool) error {
	nodes, err := t.Kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	ours := func(one corev1.Taint) bool { return one.Key == OutOfDate }
	for _, node := range nodes.Items {
		if old[node.Name] == slices.ContainsFunc(node.Spec.Taints, ours) {
			continue
		}
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			node, err := t.Kube.CoreV1().Nodes().Get(ctx, node.Name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			node.Spec.Taints = slices.DeleteFunc(node.Spec.Taints, ours)
			if old[node.Name] {
				node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{Key: OutOfDate, Effect: corev1.TaintEffectNoSchedule})
			}
			_, err = t.Kube.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{})
			return err
		})
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// move deletes the pods on a node that use these volumes, and tells Kubernetes that the node uses the volumes no more.
// Kubernetes would otherwise wait for the node to say so.
func (t *Takeover) move(ctx context.Context, node string, volumes map[string]*Mirror) error {
	found, err := t.Kube.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	went := map[string]string{} // the volumes by their claims, which are namespace/name
	for _, one := range found.Items {
		if csi := one.Spec.CSI; csi != nil && csi.Driver == t.Driver && volumes[csi.VolumeHandle] != nil && one.Spec.ClaimRef != nil {
			went[one.Spec.ClaimRef.Namespace+"/"+one.Spec.ClaimRef.Name] = csi.VolumeHandle
		}
	}
	pods, err := t.Kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + node})
	if err != nil {
		return err
	}
	stay := map[string]bool{} // volumes
	for _, pod := range pods.Items {
		uses, others := claims(pod, went)
		if pod.Spec.NodeName != node || len(uses) == 0 {
			continue
		}
		if others {
			// Another of its volumes is on the old node only, and may be written to there.
			klog.Warningf("%s/%s stays on %s: it also has a volume that did not go on elsewhere", pod.Namespace, pod.Name, node)
			for _, id := range uses {
				stay[id] = true
			}
			continue
		}
		// By its uid: a pod of the same name may be on another node already.
		err := t.Kube.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{
			GracePeriodSeconds: ptr.To[int64](0), Preconditions: &metav1.Preconditions{UID: &pod.UID},
		})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return err
		}
		klog.Infof("%s/%s leaves %s: its volume went on at the other half", pod.Namespace, pod.Name, node)
	}
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		of, err := t.Kube.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
		if err != nil {
			return err
		}
		before := len(of.Status.VolumesInUse)
		of.Status.VolumesInUse = slices.DeleteFunc(of.Status.VolumesInUse, func(name corev1.UniqueVolumeName) bool {
			for id := range volumes {
				if !stay[id] && string(name) == "kubernetes.io/csi/"+t.Driver+"^"+id {
					return true
				}
			}
			return false
		})
		if len(of.Status.VolumesInUse) == before {
			return nil
		}
		_, err = t.Kube.CoreV1().Nodes().UpdateStatus(ctx, of, metav1.UpdateOptions{})
		return err
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// Able gives the nodes that can keep halves: those where the driver told Kubernetes this label.
func Able(ctx context.Context, kube kubernetes.Interface, driver, label string) ([]string, error) {
	nodes, err := kube.StorageV1().CSINodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var able []string
	for _, node := range nodes.Items {
		for _, one := range node.Spec.Drivers {
			if one.Name == driver && slices.Contains(one.TopologyKeys, label) {
				able = append(able, one.NodeID)
			}
		}
	}
	return able, nil
}

// claims gives those of the volumes that a pod uses, and whether it uses another one too.
func claims(pod corev1.Pod, went map[string]string) (uses []string, others bool) {
	for _, volume := range pod.Spec.Volumes {
		name := ""
		if volume.PersistentVolumeClaim != nil {
			name = volume.PersistentVolumeClaim.ClaimName
		} else if volume.Ephemeral != nil {
			name = pod.Name + "-" + volume.Name
		} else {
			continue
		}
		if id := went[pod.Namespace+"/"+name]; id != "" {
			uses = append(uses, id)
		} else {
			others = true
		}
	}
	return uses, others
}
