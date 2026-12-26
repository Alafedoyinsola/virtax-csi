// Package failover moves the pods of a node whose machine is dead to other nodes at once.
//
// Kubernetes alone cannot: a node that says nothing may be dead or only cut off, and if it still writes to a volume, a
// second node that mounts the volume destroys it. So Kubernetes waits for minutes, and a StatefulSet's pod for a person.
// virtax knows more, and this goes by what it knows for certain:
//
//   - A machine that is stopped, and wanted stopped, writes nothing. That is proof.
//   - A machine whose worker went silent is still said to run, as it may. That is no proof, and nothing is done.
//   - A machine that is not there any more is no proof either: virtax lets one be removed while its worker is silent.
//   - A hibernated machine has its file systems open in the memory it kept, and will go on writing. It is left alone.
//
// What is done is done in this order: the node's volumes are unplugged from its machine, so that it could not write to
// them even if somebody started it this very moment. Only then is Kubernetes told, with the taint it has for this
// (node.kubernetes.io/out-of-service), and the node's pods are deleted. Every step can be repeated, and the whole is
// repeated for as long as the machine is stopped, so it does not matter where a watcher dies.
package failover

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

	"github.com/Alafedoyinsola/virtax-csi/internal/pb/cluster"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/machine"
)

// Since is the annotation of a node that was given up here, with the time. Without it, the taint is somebody else's.
const Since = "csi.virtax.dev/out-of-service-since"

// Volumes is what the watcher needs of the driver.
type Volumes interface {
	// Machines are the machines of this Kubernetes cluster.
	Machines(ctx context.Context) ([]*cluster.Placed, error)
	// Fence unplugs every volume of a machine, and gives the machine as it is after that.
	Fence(ctx context.Context, from *cluster.Placed) (*cluster.Placed, error)
}

// Watcher looks after the nodes. One runs at a time.
type Watcher struct {
	Kube    kubernetes.Interface
	Volumes Volumes
	Driver  string        // the CSI driver's name, by which its nodes are known
	After   time.Duration // a machine has to be stopped for this long: one that is started again at once is no dead node
	Every   time.Duration
	Now     func() time.Time
	stopped map[string]time.Time
}

// Dead reports whether virtax knows that a machine does not run and is not about to.
func Dead(m *cluster.Placed) bool {
	return m != nil && m.GetPhase() == machine.Phase_PHASE_STOPPED && m.GetWanted() == machine.Phase_PHASE_STOPPED
}

// Run looks again and again until the context ends.
func (w *Watcher) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if err := w.Look(ctx); err != nil && ctx.Err() == nil {
			klog.Errorf("looking after the nodes: %v", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(w.Every):
		}
	}
}

// Look compares the nodes with their machines once.
func (w *Watcher) Look(ctx context.Context) error {
	machines, err := w.Volumes.Machines(ctx)
	if err != nil {
		return fmt.Errorf("the machines: %w", err)
	}
	registered, err := w.Kube.StorageV1().CSINodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	if w.stopped == nil {
		w.stopped = map[string]time.Time{}
	}
	var failures []error
	for _, one := range registered.Items {
		id := ""
		for _, driver := range one.Spec.Drivers {
			if driver.Name == w.Driver {
				id = driver.NodeID
			}
		}
		of := find(machines, id)
		if !Dead(of) {
			delete(w.stopped, one.Name)
			if of.GetPhase() == machine.Phase_PHASE_RUNNING {
				if err := w.welcome(ctx, one.Name); err != nil {
					failures = append(failures, fmt.Errorf("the node %s: %w", one.Name, err))
				}
			}
			continue
		}
		since, known := w.stopped[one.Name]
		if !known {
			since = w.Now()
			w.stopped[one.Name] = since
		}
		if w.Now().Sub(since) < w.After {
			continue
		}
		if err := w.giveUp(ctx, one.Name, of); err != nil {
			failures = append(failures, fmt.Errorf("the node %s: %w", one.Name, err))
		}
	}
	return errors.Join(failures...)
}

// find is the machine a node's id stands for, or nil when none does or more than one.
func find(machines []*cluster.Placed, id string) *cluster.Placed {
	var found *cluster.Placed
	for _, one := range machines {
		if id == "" || one.GetId() != id && one.GetName() != id {
			continue
		}
		if found != nil {
			return nil
		}
		found = one
	}
	return found
}

func outOfService(now time.Time) corev1.Taint {
	return corev1.Taint{
		Key: corev1.TaintNodeOutOfService, Value: "machine-stopped", Effect: corev1.TaintEffectNoExecute,
		TimeAdded: ptr.To(metav1.NewTime(now)),
	}
}

func (w *Watcher) giveUp(ctx context.Context, name string, of *cluster.Placed) error {
	after, err := w.Volumes.Fence(ctx, of)
	if err != nil {
		return fmt.Errorf("unplugging its volumes: %w", err)
	}
	if !Dead(after) {
		return fmt.Errorf("its machine %s was started while its volumes were unplugged", of.GetId())
	}
	now, first := w.Now(), false
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		node, err := w.Kube.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if slices.ContainsFunc(node.Spec.Taints, func(t corev1.Taint) bool { return t.Key == corev1.TaintNodeOutOfService }) {
			return nil
		}
		node.Spec.Taints = append(node.Spec.Taints, outOfService(now))
		if node.Annotations == nil {
			node.Annotations = map[string]string{}
		}
		node.Annotations[Since] = now.UTC().Format(time.RFC3339)
		_, err = w.Kube.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{})
		first = err == nil
		return err
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("tainting it: %w", err)
	}
	if first {
		klog.Infof("the node %s is out of service: virtax stopped its machine %s. Its volumes are unplugged", name, of.GetId())
		w.tell(ctx, name, "MachineStopped", fmt.Sprintf("virtax says that the machine %s is stopped: its volumes are unplugged and its pods deleted", of.GetId()))
	}
	return w.clear(ctx, name)
}

// clear deletes the node's pods without waiting for its kubelet, which is dead. Those that tolerate the taint, as a
// DaemonSet's may, are to stay.
func (w *Watcher) clear(ctx context.Context, name string) error {
	pods, err := w.Kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + name})
	if err != nil {
		return err
	}
	taint := outOfService(w.Now())
	var failures []error
	for _, pod := range pods.Items {
		if pod.Spec.NodeName != name || tolerates(pod.Spec.Tolerations, taint) || pod.Annotations[corev1.MirrorPodAnnotationKey] != "" {
			continue
		}
		// By its uid: a pod of the same name may be on another node already.
		err := w.Kube.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{
			GracePeriodSeconds: ptr.To[int64](0), Preconditions: &metav1.Preconditions{UID: &pod.UID},
		})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func tolerates(all []corev1.Toleration, taint corev1.Taint) bool {
	return slices.ContainsFunc(all, func(t corev1.Toleration) bool {
		if t.Effect != "" && t.Effect != taint.Effect || t.TolerationSeconds != nil {
			return false
		}
		if t.Operator == corev1.TolerationOpExists {
			return t.Key == "" || t.Key == taint.Key
		}
		return t.Key == taint.Key && t.Value == taint.Value
	})
}

// welcome lets pods back on a node this watcher gave up, once its new kubelet has said that it is ready. What an old
// one said last stays in the node's status, so the time counts.
func (w *Watcher) welcome(ctx context.Context, name string) error {
	node, err := w.Kube.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	since, err := time.Parse(time.RFC3339, node.Annotations[Since])
	if err != nil {
		return nil // not given up here
	}
	if !slices.ContainsFunc(node.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue && c.LastHeartbeatTime.After(since)
	}) {
		return nil
	}
	node.Spec.Taints = slices.DeleteFunc(node.Spec.Taints, func(t corev1.Taint) bool { return t.Key == corev1.TaintNodeOutOfService })
	delete(node.Annotations, Since)
	if _, err := w.Kube.CoreV1().Nodes().Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		return err
	}
	klog.Infof("the node %s is back in service", name)
	w.tell(ctx, name, "MachineRuns", "the node's machine runs again and its kubelet is ready")
	return nil
}

func (w *Watcher) tell(ctx context.Context, name, reason, text string) {
	now := metav1.NewTime(w.Now())
	_, err := w.Kube.CoreV1().Events(metav1.NamespaceDefault).Create(ctx, &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{GenerateName: name + ".", Namespace: metav1.NamespaceDefault},
		InvolvedObject: corev1.ObjectReference{Kind: "Node", Name: name, UID: "", APIVersion: "v1"},
		Reason:         reason, Message: text, Type: corev1.EventTypeNormal, Count: 1,
		FirstTimestamp: now, LastTimestamp: now, Source: corev1.EventSource{Component: w.Driver},
	}, metav1.CreateOptions{})
	if err != nil {
		klog.Warningf("an event about %s: %v", name, err)
	}
}
