package driver

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	"github.com/Alafedoyinsola/virtax-csi/internal/mirror"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/cluster"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/control/disk"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/machine"
	"github.com/Alafedoyinsola/virtax-csi/internal/virtax"
)

const (
	// ParameterMirrored is the parameter of a StorageClass whose volumes are on two virtax servers.
	ParameterMirrored = "mirrored"
	// TopologyNode is the label Kubernetes puts on a node with its id: a mirrored volume can be used on two nodes only.
	TopologyNode = "csi.virtax.dev/node"
	// TopologyMirrors is the label of a node that can keep halves.
	TopologyMirrors = "csi.virtax.dev/mirrors"
)

// kubed turns what Kubernetes said about a mirror into an answer of this driver.
func kubed(doing string, err error) error {
	switch _, own := err.(interface{ GRPCStatus() *status.Status }); {
	case err == nil || own:
		return err
	case errors.Is(err, mirror.ErrInUse):
		return status.Errorf(codes.FailedPrecondition, "%s: %v", doing, err)
	case errors.Is(err, mirror.ErrOutOfDate):
		return status.Errorf(codes.Unavailable, "%s: %v", doing, err)
	}
	return status.Errorf(codes.Unavailable, "%s: Kubernetes says: %v", doing, err)
}

func (c *Controller) createMirrored(ctx context.Context, request *csi.CreateVolumeRequest, size, limit uint64) (*csi.CreateVolumeResponse, error) {
	if c.Mirrors == nil {
		return nil, wrong("this driver was started without mirrored volumes")
	}
	if request.GetVolumeContentSource() != nil {
		return nil, wrong("a mirrored volume cannot be made from a snapshot or from another volume")
	}
	// The name is made of the one CSI gave, and Kubernetes has each name once: so a repeated call finds the same mirror.
	name := "m" + key(c.Cluster, kindVolume, request.GetName())[:19]
	release, ok := c.locks.take(name)
	if !ok {
		return nil, busy(request.GetName())
	}
	defer release()
	m, err := c.Mirrors.Get(ctx, name)
	if apierrors.IsNotFound(err) {
		m, err = c.mirror(ctx, name, request, size)
	}
	if err != nil {
		return nil, kubed("making the mirrored volume", err)
	}
	if m.Status.Removed {
		return nil, status.Errorf(codes.Aborted, "the volume %q is being removed", request.GetName())
	}
	if has := uint64(m.Spec.Size); has < size || limit > 0 && has > limit {
		return nil, status.Errorf(codes.AlreadyExists, "the volume %q exists with %d bytes", request.GetName(), has)
	}
	made := &csi.Volume{VolumeId: m.ID(), CapacityBytes: m.Spec.Size}
	for _, half := range m.Spec.Halves {
		made.AccessibleTopology = append(made.AccessibleTopology, &csi.Topology{Segments: map[string]string{TopologyNode: half.Node}})
	}
	return &csi.CreateVolumeResponse{Volume: made}, nil
}

// mirror makes the two disks and the object that joins them.
func (c *Controller) mirror(ctx context.Context, name string, request *csi.CreateVolumeRequest, size uint64) (*mirror.Mirror, error) {
	wanted := ""
	if first := request.GetAccessibilityRequirements().GetPreferred(); len(first) > 0 {
		wanted = first[0].GetSegments()[TopologyNode] // where Kubernetes wants to put the pod
	}
	nodes, err := c.places(ctx, wanted)
	if err != nil {
		return nil, err
	}
	m := &mirror.Mirror{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: mirror.Spec{Size: int64(size)}}
	// DRBD keeps its own data at the end of each disk: one bit for 4 KiB, and a log.
	room := (size + size/16384 + 3*mib - 1) / mib * mib
	for n, node := range nodes {
		half := strconv.Itoa(n)
		made, err := c.once(ctx, key(c.Cluster, kindHalf, request.GetName()+"\x00"+half), func(labels map[string]string) (*machine.Disk, error) {
			labels[labelKind], labels[labelMirror] = kindHalf, name
			return c.API.Disks.Create(ctx, &disk.CreateRequest{Size: room, Described: described(request.GetName()+"-"+half, labels)})
		})
		if err != nil {
			return nil, said("making half of the volume", err)
		}
		if made, err = c.ready(ctx, made); err != nil {
			return nil, err
		}
		m.Spec.Halves = append(m.Spec.Halves, mirror.Half{Node: node, Disk: made.GetId()})
	}
	c.numbers.Lock()
	defer c.numbers.Unlock()
	if m.Spec.Number, err = c.number(ctx, nil); err != nil {
		return nil, err
	}
	made, err := c.Mirrors.Create(ctx, m)
	if apierrors.IsAlreadyExists(err) {
		return c.Mirrors.Get(ctx, name)
	}
	if err != nil {
		return nil, err
	}
	// Another controller, while it hands over to this one, may have given the same number away.
	if _, err := c.number(ctx, made); err != nil {
		return nil, errors.Join(err, c.Mirrors.Delete(ctx, name))
	}
	return made, nil
}

// number gives the smallest one that no mirror has. With a mirror given, it checks that nobody had its number before.
func (c *Controller) number(ctx context.Context, of *mirror.Mirror) (int64, error) {
	all, err := c.Mirrors.List(ctx)
	if err != nil {
		return 0, err
	}
	taken := map[int64]bool{}
	for _, one := range all {
		taken[one.Spec.Number] = true
		if of != nil && one.Name != of.Name && one.Spec.Number == of.Spec.Number {
			return 0, status.Errorf(codes.Aborted, "the mirrors %s and %s have the same number", of.Name, one.Name)
		}
	}
	for free := int64(1); ; free++ {
		if !taken[free] {
			return free, nil
		}
	}
}

// places chooses the two nodes: the wanted one, if it can keep a half, and one on another server. Those with the fewest
// halves come first.
func (c *Controller) places(ctx context.Context, wanted string) ([]string, error) {
	machines, err := c.Machines(ctx)
	if err != nil {
		return nil, err
	}
	nodes, err := c.Able(ctx)
	if err != nil {
		return nil, err
	}
	all, err := c.Mirrors.List(ctx)
	if err != nil {
		return nil, err
	}
	halves := map[string]int{}
	for _, one := range all {
		for _, half := range one.Spec.Halves {
			halves[half.Node]++
		}
	}
	slices.SortFunc(nodes, func(a, b string) int {
		return cmp.Or(cmp.Compare(halves[a], halves[b]), cmp.Compare(a, b))
	})
	if at := slices.Index(nodes, wanted); at > 0 {
		nodes = slices.Insert(slices.Delete(nodes, at, at+1), 0, wanted)
	}
	first, server := "", ""
	for _, node := range nodes {
		on := slices.IndexFunc(machines, func(m *cluster.Placed) bool { return m.GetId() == node || m.GetName() == node })
		if on < 0 || machines[on].GetPhase() != machine.Phase_PHASE_RUNNING || machines[on].GetOn() == "" {
			continue
		}
		if first == "" {
			first, server = node, machines[on].GetOn()
		} else if machines[on].GetOn() != server {
			return []string{first, node}, nil
		}
	}
	return nil, status.Errorf(codes.ResourceExhausted, "a mirrored volume needs two nodes with DRBD, running on two virtax servers: of those with DRBD (%s) no two do", strings.Join(nodes, ", "))
}

func (c *Controller) mirrored(ctx context.Context, name string) (*mirror.Mirror, error) {
	if c.Mirrors == nil {
		return nil, status.Error(codes.FailedPrecondition, "this driver was started without mirrored volumes")
	}
	m, err := c.Mirrors.Get(ctx, name)
	if apierrors.IsNotFound(err) || err == nil && m.Status.Removed {
		return nil, status.Errorf(codes.NotFound, "there is no volume %q", mirror.Prefix+name)
	}
	return m, kubed("reading the mirror", err)
}

// publishMirrored plugs both halves in, for the other node has to follow. It lets one node use the volume.
func (c *Controller) publishMirrored(ctx context.Context, name, node string) (*csi.ControllerPublishVolumeResponse, error) {
	release, ok := c.locks.take(name)
	if !ok {
		return nil, busy(name)
	}
	defer release()
	m, err := c.mirrored(ctx, name)
	if err != nil {
		return nil, err
	}
	mine, other, ok := m.Half(node)
	if !ok {
		if found, err := c.node(ctx, node); err != nil || found == nil {
			return nil, errors.Join(err, status.Errorf(codes.NotFound, "there is no machine for the node %q", node))
		}
		return nil, status.Errorf(codes.FailedPrecondition, "%s has no half on %s", m.ID(), node)
	}
	if err := m.Copy().Publish(node); err != nil {
		return nil, kubed("publishing "+m.ID()+" at "+node, err)
	}
	if err := c.give(ctx, mine); err != nil {
		return nil, err
	}
	if err := c.give(ctx, other); err != nil {
		if !m.Status.Made {
			return nil, err
		}
		klog.Warningf("%s goes on without its other half: %v", m.ID(), err)
	}
	if _, err = mirror.Change(ctx, c.Mirrors, name, func(m *mirror.Mirror) error { return m.Publish(node) }); err != nil {
		return nil, kubed("publishing "+m.ID()+" at "+node, err)
	}
	return &csi.ControllerPublishVolumeResponse{}, nil
}

// give plugs a half into its node's machine, if it is not there.
func (c *Controller) give(ctx context.Context, half mirror.Half) error {
	ctx, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	node, err := c.node(ctx, half.Node)
	if err != nil {
		return err
	}
	if node == nil {
		return status.Errorf(codes.NotFound, "there is no machine for the node %q", half.Node)
	}
	return c.plug(ctx, node, half.Disk)
}

// unpublishMirrored leaves both halves where they are. It may be told to while the node still writes, as when Kubernetes
// has lost its patience. That does no harm: while the halves see each other DRBD lets only one node use them, and when
// they do not, only one can claim.
func (c *Controller) unpublishMirrored(ctx context.Context, name, node string) error {
	if c.Mirrors == nil {
		return status.Error(codes.FailedPrecondition, "this driver was started without mirrored volumes")
	}
	_, err := mirror.Change(ctx, c.Mirrors, name, func(m *mirror.Mirror) error {
		if node == "" || m.Status.Primary == node {
			m.Status.Primary = ""
		}
		return nil
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return kubed("unpublishing the volume", err)
}

// deleteMirrored has the nodes let go of the halves before these are unplugged and removed.
func (c *Controller) deleteMirrored(ctx context.Context, name string) error {
	if c.Mirrors == nil {
		return status.Error(codes.FailedPrecondition, "this driver was started without mirrored volumes")
	}
	release, ok := c.locks.take(name)
	if !ok {
		return busy(name)
	}
	defer release()
	m, err := mirror.Change(ctx, c.Mirrors, name, func(m *mirror.Mirror) error {
		if m.Status.Primary != "" {
			return status.Errorf(codes.FailedPrecondition, "%s is in use on %s", m.ID(), m.Status.Primary)
		}
		m.Status.Removed = true
		return nil
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return kubed("removing the volume", err)
	}
	for _, half := range m.Spec.Halves {
		if err := c.takeBack(ctx, name, half); err != nil {
			return err
		}
	}
	if err := c.Mirrors.Delete(ctx, name); !apierrors.IsNotFound(err) {
		return kubed("removing the mirror", err)
	}
	return nil
}

func (c *Controller) takeBack(ctx context.Context, name string, half mirror.Half) error {
	found, err := c.mine(ctx, half.Disk, kindHalf)
	if err != nil || found == nil {
		return err
	}
	holder, err := c.holder(ctx, half.Disk)
	if err != nil {
		return err
	}
	if holder != nil {
		for tries := 0; !stopped(holder); tries++ {
			m, err := c.Mirrors.Get(ctx, name)
			if err != nil {
				return kubed("reading the mirror", err)
			}
			if m.Status.Halves[half.Node].Gone {
				break
			}
			if tries == 20 {
				return status.Errorf(codes.Unavailable, "%s has not let go of its half yet", half.Node)
			}
			select {
			case <-ctx.Done():
				return status.FromContextError(ctx.Err()).Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
		if err := c.unplug(ctx, holder, half.Disk); err != nil {
			return err
		}
	}
	_, err = virtax.Again(ctx, func() (*disk.RemoveAnswer, error) {
		return c.API.Disks.Remove(ctx, &disk.RemoveRequest{Disk: half.Disk})
	})
	if virtax.Missing(err) {
		return nil
	}
	return said("removing "+half.Disk, err)
}
