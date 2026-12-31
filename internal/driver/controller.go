package driver

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"

	"github.com/Alafedoyinsola/virtax-csi/internal/mirror"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/cluster"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/control/disk"
	controlmachine "github.com/Alafedoyinsola/virtax-csi/internal/pb/control/machine"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/machine"
	"github.com/Alafedoyinsola/virtax-csi/internal/virtax"
)

const (
	mib         = 1 << 20
	gib         = 1 << 30
	defaultSize = gib
	smallest    = 16 * mib // room for a file system
)

// Controller makes, copies and plugs disks. It runs once for a Kubernetes cluster, and may be killed at any moment:
// everything it has to know again is in the labels of the disks, and for mirrored volumes in Kubernetes.
type Controller struct {
	csi.UnimplementedControllerServer
	API     *virtax.Client
	Cluster string       // tells this Kubernetes cluster's disks from others on the same virtax
	Most    int          // the disks one machine takes besides its boot disk
	Mirrors mirror.Store // nil when there are to be no mirrored volumes
	// Able gives the nodes that can keep halves of mirrored volumes.
	Able    func(ctx context.Context) ([]string, error)
	locks   locks
	numbers sync.Mutex
}

func (c *Controller) ControllerGetCapabilities(context.Context, *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	answer := &csi.ControllerGetCapabilitiesResponse{}
	for _, can := range []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
		csi.ControllerServiceCapability_RPC_LIST_VOLUMES,
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
		csi.ControllerServiceCapability_RPC_LIST_SNAPSHOTS,
		csi.ControllerServiceCapability_RPC_CLONE_VOLUME,
		csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
		csi.ControllerServiceCapability_RPC_SINGLE_NODE_MULTI_WRITER,
	} {
		answer.Capabilities = append(answer.Capabilities, &csi.ControllerServiceCapability{
			Type: &csi.ControllerServiceCapability_Rpc{Rpc: &csi.ControllerServiceCapability_RPC{Type: can}},
		})
	}
	return answer, nil
}

func (c *Controller) CreateVolume(ctx context.Context, request *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	if request.GetName() == "" {
		return nil, wrong("a volume needs a name")
	}
	if err := supported(request.GetVolumeCapabilities()); err != nil {
		return nil, err
	}
	mirrored := false
	for name, value := range request.GetParameters() {
		if name == ParameterMirrored && (value == "true" || value == "false") {
			mirrored = value == "true"
		} else if !strings.HasPrefix(name, "csi.storage.k8s.io/") {
			return nil, wrong("the driver has no parameter %q that can be %q", name, value)
		}
	}
	size, limit, err := sized(request.GetCapacityRange())
	if err != nil {
		return nil, err
	}
	if mirrored {
		return c.createMirrored(ctx, request, size, limit)
	}
	id := key(c.Cluster, kindVolume, request.GetName())
	release, ok := c.locks.take(id)
	if !ok {
		return nil, busy(request.GetName())
	}
	defer release()

	source := ""
	if from := request.GetVolumeContentSource(); from != nil {
		kind := kindVolume
		source = from.GetVolume().GetVolumeId()
		if from.GetSnapshot() != nil {
			kind, source = kindSnapshot, from.GetSnapshot().GetSnapshotId()
		}
		origin, err := c.mine(ctx, source, kind)
		if err != nil {
			return nil, err
		}
		if origin == nil {
			return nil, status.Errorf(codes.NotFound, "there is no %s %q to copy", kind, source)
		}
		if size = max(size, origin.GetSize()); limit > 0 && size > limit {
			return nil, status.Errorf(codes.OutOfRange, "the %s has %d bytes, more than the limit of %d", kind, origin.GetSize(), limit)
		}
	}

	made, err := c.once(ctx, id, func(labels map[string]string) (*machine.Disk, error) {
		labels[labelKind], labels[labelSource], labels[labelSize] = kindVolume, source, strconv.FormatUint(size, 10)
		if source != "" {
			return c.API.Disks.Copy(ctx, &disk.CopyRequest{Disk: source, Described: described(request.GetName(), labels)})
		}
		return c.API.Disks.Create(ctx, &disk.CreateRequest{Size: size, Described: described(request.GetName(), labels)})
	})
	if err != nil {
		return nil, said("making the volume", err)
	}
	if made.GetLabels()[labelSource] != source {
		return nil, status.Errorf(codes.AlreadyExists, "the volume %q exists and has another source", request.GetName())
	}
	// A copy starts as large as its source. If the driver died before it grew the copy, the label says how large it was
	// to be, so the volume is not taken for one that somebody asked to be small.
	asked, _ := strconv.ParseUint(made.GetLabels()[labelSize], 10, 64)
	if has := max(made.GetSize(), asked); has < size || limit > 0 && has > limit {
		return nil, status.Errorf(codes.AlreadyExists, "the volume %q exists with %d bytes", request.GetName(), has)
	}
	if made, err = c.ready(ctx, made); err != nil {
		return nil, err
	}
	if made.GetSize() < asked {
		if made, err = virtax.Again(ctx, func() (*machine.Disk, error) {
			return c.API.Disks.Grow(ctx, &disk.GrowRequest{Disk: made.GetId(), Size: asked})
		}); err != nil {
			return nil, said("growing the copy", err)
		}
	}
	return &csi.CreateVolumeResponse{Volume: &csi.Volume{
		VolumeId: made.GetId(), CapacityBytes: int64(made.GetSize()), ContentSource: request.GetVolumeContentSource(),
	}}, nil
}

// once makes the disk that has this key, or finds the one made by an earlier call whose answer was lost. virtax lets
// two disks have one name, so the key is looked for before and again after: should two controllers have made one each
// (while one takes over from the other), both keep the older and the younger is removed.
func (c *Controller) once(ctx context.Context, id string, create func(labels map[string]string) (*machine.Disk, error)) (*machine.Disk, error) {
	found, err := c.keyed(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(found) > 0 {
		return found[0], nil
	}
	made, err := virtax.Again(ctx, func() (*machine.Disk, error) {
		return create(map[string]string{virtax.LabelCluster: c.Cluster, labelKey: id})
	})
	if err != nil {
		return nil, err
	}
	if found, err = c.keyed(ctx, id); err != nil {
		return nil, err
	}
	if len(found) == 0 || found[0].GetId() == made.GetId() {
		return made, nil
	}
	klog.Warningf("removing %s: %s was made for the same name before it", made.GetId(), found[0].GetId())
	if _, err = c.API.Disks.Remove(ctx, &disk.RemoveRequest{Disk: made.GetId()}); err != nil && !virtax.Missing(err) {
		return nil, err
	}
	return found[0], nil
}

// keyed lists the disks with this key, the oldest first.
func (c *Controller) keyed(ctx context.Context, id string) ([]*machine.Disk, error) {
	return c.disks(ctx, map[string]string{virtax.LabelCluster: c.Cluster, labelKey: id}, func(a, b *machine.Disk) int {
		return cmp.Or(a.GetMade().AsTime().Compare(b.GetMade().AsTime()), cmp.Compare(a.GetId(), b.GetId()))
	})
}

func (c *Controller) disks(ctx context.Context, labels map[string]string, order func(a, b *machine.Disk) int) ([]*machine.Disk, error) {
	answer, err := virtax.Again(ctx, func() (*disk.ListAnswer, error) {
		return c.API.Disks.List(ctx, &disk.ListRequest{Matching: &machine.Matching{Labels: labels}})
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(answer.GetDisks(), order)
	return answer.GetDisks(), nil
}

// ready waits for a disk. One that failed is removed, so that the next call starts afresh and does not find it again.
func (c *Controller) ready(ctx context.Context, made *machine.Disk) (*machine.Disk, error) {
	if made.GetReady() {
		return made, nil
	}
	answer, err := c.API.Disks.Ready(ctx, &disk.ReadyRequest{Disk: made.GetId()})
	if err != nil {
		return nil, said("waiting for "+made.GetId(), err)
	}
	if answer.Failed != nil {
		if _, err := c.API.Disks.Remove(ctx, &disk.RemoveRequest{Disk: made.GetId()}); err != nil {
			klog.Warningf("%s failed and cannot be removed: %v", made.GetId(), err)
		}
		return nil, status.Errorf(codes.Internal, "virtax could not make %s: %s", made.GetId(), answer.GetFailed())
	}
	return answer, nil
}

// mine is the disk with this id when this driver made it for this Kubernetes cluster, or nil. virtax also has disks
// that machines boot from: an id somebody wrote into a PersistentVolume must not get those removed or plugged.
func (c *Controller) mine(ctx context.Context, id, kind string) (*machine.Disk, error) {
	if _, ok := mirror.NameOf(id); ok {
		return nil, status.Errorf(codes.FailedPrecondition, "%s is a mirrored volume, which can be neither copied nor grown yet", id)
	}
	if !isDisk(id) {
		return nil, nil
	}
	found, err := virtax.Again(ctx, func() (*machine.Disk, error) {
		return c.API.Disks.Get(ctx, &disk.GetRequest{Disk: id})
	})
	if virtax.Missing(err) {
		return nil, nil
	}
	if err != nil {
		return nil, said("reading "+id, err)
	}
	if found.GetLabels()[virtax.LabelCluster] != c.Cluster || found.GetLabels()[labelKind] != kind {
		return nil, status.Errorf(codes.FailedPrecondition, "%s is no %s of the cluster %q", id, kind, c.Cluster)
	}
	return found, nil
}

func (c *Controller) volume(ctx context.Context, id string) (*machine.Disk, error) {
	if id == "" {
		return nil, wrong("no volume is named")
	}
	found, err := c.mine(ctx, id, kindVolume)
	if err == nil && found == nil {
		err = status.Errorf(codes.NotFound, "there is no volume %q", id)
	}
	return found, err
}

func (c *Controller) remove(ctx context.Context, id, kind string) error {
	if id == "" {
		return wrong("no %s is named", kind)
	}
	release, ok := c.locks.take(id)
	if !ok {
		return busy(id)
	}
	defer release()
	found, err := c.mine(ctx, id, kind)
	if err != nil || found == nil {
		return err
	}
	_, err = virtax.Again(ctx, func() (*disk.RemoveAnswer, error) {
		return c.API.Disks.Remove(ctx, &disk.RemoveRequest{Disk: id})
	})
	if virtax.Missing(err) {
		return nil
	}
	return said("removing "+id, err)
}

func (c *Controller) DeleteVolume(ctx context.Context, request *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	if name, ok := mirror.NameOf(request.GetVolumeId()); ok {
		if err := c.deleteMirrored(ctx, name); err != nil {
			return nil, err
		}
	} else if err := c.remove(ctx, request.GetVolumeId(), kindVolume); err != nil {
		return nil, err
	}
	return &csi.DeleteVolumeResponse{}, nil
}

func (c *Controller) ControllerPublishVolume(ctx context.Context, request *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	if request.GetVolumeId() == "" || request.GetNodeId() == "" {
		return nil, wrong("a volume and a node have to be named")
	}
	if err := supported([]*csi.VolumeCapability{request.GetVolumeCapability()}); err != nil {
		return nil, err
	}
	if request.GetReadonly() {
		return nil, wrong("virtax plugs no disk in read-only")
	}
	id := request.GetVolumeId()
	if name, ok := mirror.NameOf(id); ok {
		return c.publishMirrored(ctx, name, request.GetNodeId())
	}
	release, ok := c.locks.take(id)
	if !ok {
		return nil, busy(id)
	}
	defer release()
	if _, err := c.volume(ctx, id); err != nil {
		return nil, err
	}
	node, err := c.node(ctx, request.GetNodeId())
	if err != nil {
		return nil, err
	}
	if node == nil {
		return nil, status.Errorf(codes.NotFound, "there is no machine for the node %q", request.GetNodeId())
	}
	if err := c.plug(ctx, node, id); err != nil {
		return nil, err
	}
	return &csi.ControllerPublishVolumeResponse{PublishContext: map[string]string{SerialKey: Serial(id)}}, nil
}

// stopped reports whether virtax knows that a machine does not run and is not about to.
func stopped(m *cluster.Placed) bool {
	return m.GetPhase() == machine.Phase_PHASE_STOPPED && m.GetWanted() == machine.Phase_PHASE_STOPPED
}

// plug gives a disk to a node's machine, if it does not have it.
func (c *Controller) plug(ctx context.Context, node *cluster.Placed, id string) error {
	// Else a late call would give a dead node a disk again that failover has just taken from it.
	if stopped(node) {
		return status.Errorf(codes.Unavailable, "the machine %s of the node is stopped", node.GetId())
	}
	holder, err := c.holder(ctx, id)
	if err != nil {
		return err
	}
	if holder.GetId() == node.GetId() {
		return nil
	}
	if holder != nil {
		// virtax knows what Kubernetes can only guess when a node goes silent: that the machine is stopped and nobody
		// wants it to run. Then nothing can write to the disk any more, and it can be taken at once.
		if !stopped(holder) {
			return status.Errorf(codes.FailedPrecondition, "%s is plugged into %s (%s)", id, holder.GetId(), holder.GetName())
		}
		klog.Infof("taking %s from %s, which is stopped", id, holder.GetId())
		if err := c.unplug(ctx, holder, id); err != nil {
			return err
		}
	}
	// virtax takes more disks than a machine shows, and says nothing about those it does not show.
	if has := len(blocks(node.GetShape())) - 1; has >= c.Most {
		return status.Errorf(codes.ResourceExhausted, "%s has %d disks, the most it takes", node.GetId(), has)
	}
	_, err = virtax.Again(ctx, func() (*cluster.Placed, error) {
		return c.API.Machines.Plug(ctx, &controlmachine.PlugRequest{Machine: node.GetId(), Device: &machine.Device{
			Kind: &machine.Device_Block{Block: &machine.BlockDevice{Name: Serial(id), Disk: id}},
		}})
	})
	return said("plugging "+id+" into "+node.GetId(), err)
}

func (c *Controller) ControllerUnpublishVolume(ctx context.Context, request *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	id := request.GetVolumeId()
	if id == "" {
		return nil, wrong("no volume is named")
	}
	if name, ok := mirror.NameOf(id); ok {
		if err := c.unpublishMirrored(ctx, name, request.GetNodeId()); err != nil {
			return nil, err
		}
		return &csi.ControllerUnpublishVolumeResponse{}, nil
	}
	release, ok := c.locks.take(id)
	if !ok {
		return nil, busy(id)
	}
	defer release()
	done := &csi.ControllerUnpublishVolumeResponse{}
	found, err := c.mine(ctx, id, kindVolume)
	if err != nil {
		return nil, err
	}
	if found == nil {
		return done, nil
	}
	holder, err := c.holder(ctx, id)
	if err != nil {
		return nil, err
	}
	// The volume may be on another node by now. Then the node named here is rid of it already.
	if holder == nil || request.GetNodeId() != "" && request.GetNodeId() != holder.GetId() && request.GetNodeId() != holder.GetName() {
		return done, nil
	}
	if err := c.unplug(ctx, holder, id); err != nil {
		return nil, err
	}
	return done, nil
}

func (c *Controller) unplug(ctx context.Context, from *cluster.Placed, id string) error {
	for name, has := range blocks(from.GetShape()) {
		if has != id {
			continue
		}
		if name == "boot" {
			return status.Errorf(codes.FailedPrecondition, "%s boots from %s", from.GetId(), id)
		}
		_, err := virtax.Again(ctx, func() (*cluster.Placed, error) {
			return c.API.Machines.Unplug(ctx, &controlmachine.UnplugRequest{Machine: from.GetId(), Name: name})
		})
		if err != nil && !virtax.Missing(err) && !virtax.Is(err, virtax.NoSuchDevice) {
			return said("unplugging "+id+" from "+from.GetId(), err)
		}
	}
	return nil
}

// holder is the machine that has the disk, or nil. virtax never gives a disk to two.
func (c *Controller) holder(ctx context.Context, id string) (*cluster.Placed, error) {
	answer, err := virtax.Again(ctx, func() (*controlmachine.ListAnswer, error) {
		return c.API.Machines.List(ctx, &controlmachine.ListRequest{Disk: &id})
	})
	if err != nil {
		return nil, said("looking for the machine that has "+id, err)
	}
	if len(answer.GetMachines()) == 0 {
		return nil, nil
	}
	return answer.GetMachines()[0], nil
}

// node is the machine a node's id stands for, or nil: the machine's own id, or its name when just one has it.
func (c *Controller) node(ctx context.Context, id string) (*cluster.Placed, error) {
	if strings.HasPrefix(id, machinePrefix) {
		found, err := virtax.Again(ctx, func() (*cluster.Placed, error) {
			return c.API.Machines.Get(ctx, &controlmachine.GetRequest{Machine: id})
		})
		if virtax.Missing(err) {
			return nil, nil
		}
		return found, said("reading "+id, err)
	}
	answer, err := virtax.Again(ctx, func() (*controlmachine.ListAnswer, error) {
		return c.API.Machines.List(ctx, &controlmachine.ListRequest{Matching: &machine.Matching{Name: &id}})
	})
	if err != nil {
		return nil, said("looking for the machine "+id, err)
	}
	named := slices.DeleteFunc(answer.GetMachines(), func(m *cluster.Placed) bool { return m.GetName() != id })
	switch len(named) {
	case 0:
		return nil, nil
	case 1:
		return named[0], nil
	}
	return nil, status.Errorf(codes.FailedPrecondition, "%d machines are named %q: a node's machine needs a name of its own", len(named), id)
}

func (c *Controller) ValidateVolumeCapabilities(ctx context.Context, request *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	if request.GetVolumeId() == "" || len(request.GetVolumeCapabilities()) == 0 {
		return nil, wrong("a volume and its capabilities have to be given")
	}
	if name, ok := mirror.NameOf(request.GetVolumeId()); ok {
		if _, err := c.mirrored(ctx, name); err != nil {
			return nil, err
		}
	} else if _, err := c.volume(ctx, request.GetVolumeId()); err != nil {
		return nil, err
	}
	if err := supported(request.GetVolumeCapabilities()); err != nil {
		return &csi.ValidateVolumeCapabilitiesResponse{Message: status.Convert(err).Message()}, nil
	}
	return &csi.ValidateVolumeCapabilitiesResponse{Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
		VolumeContext: request.GetVolumeContext(), VolumeCapabilities: request.GetVolumeCapabilities(), Parameters: request.GetParameters(),
	}}, nil
}

func (c *Controller) ControllerExpandVolume(ctx context.Context, request *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	id := request.GetVolumeId()
	if id == "" || request.GetCapacityRange() == nil {
		return nil, wrong("a volume and its new size have to be given")
	}
	size, limit, err := sized(request.GetCapacityRange())
	if err != nil {
		return nil, err
	}
	release, ok := c.locks.take(id)
	if !ok {
		return nil, busy(id)
	}
	defer release()
	found, err := c.volume(ctx, id)
	if err != nil {
		return nil, err
	}
	if limit > 0 && found.GetSize() > limit {
		return nil, status.Errorf(codes.OutOfRange, "%s has %d bytes already", id, found.GetSize())
	}
	if found.GetSize() < size {
		if found, err = virtax.Again(ctx, func() (*machine.Disk, error) {
			return c.API.Disks.Grow(ctx, &disk.GrowRequest{Disk: id, Size: size})
		}); err != nil {
			return nil, said("growing "+id, err)
		}
	}
	return &csi.ControllerExpandVolumeResponse{
		CapacityBytes: int64(found.GetSize()), NodeExpansionRequired: request.GetVolumeCapability().GetBlock() == nil,
	}, nil
}

func (c *Controller) CreateSnapshot(ctx context.Context, request *csi.CreateSnapshotRequest) (*csi.CreateSnapshotResponse, error) {
	if request.GetName() == "" || request.GetSourceVolumeId() == "" {
		return nil, wrong("a snapshot needs a name and a volume")
	}
	id := key(c.Cluster, kindSnapshot, request.GetName())
	release, ok := c.locks.take(id)
	if !ok {
		return nil, busy(request.GetName())
	}
	defer release()
	source := request.GetSourceVolumeId()
	// Before the volume: a snapshot outlives the volume it was taken of.
	found, err := c.keyed(ctx, id)
	if err != nil {
		return nil, said("looking for the snapshot", err)
	}
	if len(found) == 0 {
		if _, err := c.volume(ctx, source); err != nil {
			return nil, err
		}
	}
	made, err := c.once(ctx, id, func(labels map[string]string) (*machine.Disk, error) {
		labels[labelKind], labels[labelSource] = kindSnapshot, source
		return c.API.Disks.Copy(ctx, &disk.CopyRequest{Disk: source, Described: described(request.GetName(), labels)})
	})
	if err != nil {
		return nil, said("copying "+source, err)
	}
	if made.GetLabels()[labelSource] != source {
		return nil, status.Errorf(codes.AlreadyExists, "the snapshot %q exists and is of another volume", request.GetName())
	}
	if made, err = c.ready(ctx, made); err != nil {
		return nil, err
	}
	return &csi.CreateSnapshotResponse{Snapshot: snapshot(made)}, nil
}

func (c *Controller) DeleteSnapshot(ctx context.Context, request *csi.DeleteSnapshotRequest) (*csi.DeleteSnapshotResponse, error) {
	if err := c.remove(ctx, request.GetSnapshotId(), kindSnapshot); err != nil {
		return nil, err
	}
	return &csi.DeleteSnapshotResponse{}, nil
}

func snapshot(of *machine.Disk) *csi.Snapshot {
	return &csi.Snapshot{
		SnapshotId: of.GetId(), SourceVolumeId: of.GetLabels()[labelSource], SizeBytes: int64(of.GetSize()),
		CreationTime: of.GetMade(), ReadyToUse: of.GetReady(),
	}
}

func (c *Controller) ListVolumes(ctx context.Context, request *csi.ListVolumesRequest) (*csi.ListVolumesResponse, error) {
	page, next, err := c.page(ctx, kindVolume, request.GetStartingToken(), request.GetMaxEntries(), nil)
	if err != nil {
		return nil, err
	}
	answer := &csi.ListVolumesResponse{NextToken: next}
	for _, one := range page {
		answer.Entries = append(answer.Entries, &csi.ListVolumesResponse_Entry{
			Volume: &csi.Volume{VolumeId: one.GetId(), CapacityBytes: int64(one.GetSize())},
		})
	}
	return answer, nil
}

func (c *Controller) ListSnapshots(ctx context.Context, request *csi.ListSnapshotsRequest) (*csi.ListSnapshotsResponse, error) {
	page, next, err := c.page(ctx, kindSnapshot, request.GetStartingToken(), request.GetMaxEntries(), func(one *machine.Disk) bool {
		id, source := request.GetSnapshotId(), request.GetSourceVolumeId()
		return (id == "" || id == one.GetId()) && (source == "" || source == one.GetLabels()[labelSource])
	})
	if err != nil {
		return nil, err
	}
	answer := &csi.ListSnapshotsResponse{NextToken: next}
	for _, one := range page {
		answer.Entries = append(answer.Entries, &csi.ListSnapshotsResponse_Entry{Snapshot: snapshot(one)})
	}
	return answer, nil
}

// page lists disks by their ids. The token is the last id of the page before, so a disk that is made or removed between
// two pages moves no other.
func (c *Controller) page(ctx context.Context, kind, after string, most int32, wanted func(*machine.Disk) bool) ([]*machine.Disk, string, error) {
	if most < 0 {
		return nil, "", wrong("a page cannot have %d entries", most)
	}
	if _, mirrored := mirror.NameOf(after); after != "" && !isDisk(after) && !mirrored {
		return nil, "", status.Errorf(codes.Aborted, "%q is no token of this driver", after)
	}
	all, err := c.disks(ctx, map[string]string{virtax.LabelCluster: c.Cluster, labelKind: kind}, func(a, b *machine.Disk) int {
		return cmp.Compare(a.GetId(), b.GetId())
	})
	if err != nil {
		return nil, "", said("listing", err)
	}
	if kind == kindVolume && c.Mirrors != nil {
		mirrors, err := c.Mirrors.List(ctx)
		if err != nil {
			return nil, "", kubed("listing the mirrors", err)
		}
		slices.SortFunc(mirrors, func(a, b *mirror.Mirror) int { return cmp.Compare(a.Name, b.Name) })
		for _, one := range mirrors { // their ids come after those of all disks
			if !one.Status.Removed {
				all = append(all, &machine.Disk{Id: one.ID(), Size: uint64(one.Spec.Size)})
			}
		}
	}
	all = slices.DeleteFunc(all, func(one *machine.Disk) bool {
		return one.GetId() <= after || wanted != nil && !wanted(one)
	})
	if most == 0 || len(all) <= int(most) {
		return all, "", nil
	}
	return all[:most], all[most-1].GetId(), nil
}

// supported tells whether a virtax disk can be used this way: by one node at a time, as a file system or as it is.
func supported(capabilities []*csi.VolumeCapability) error {
	if len(capabilities) == 0 || capabilities[0] == nil {
		return wrong("no capability is given")
	}
	for _, one := range capabilities {
		if one.GetBlock() == nil && one.GetMount() == nil {
			return wrong("a capability is neither a mount nor a block")
		}
		switch one.GetAccessMode().GetMode() {
		case csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
			csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER,
			csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER,
			csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY:
		default:
			return wrong("a virtax disk is in one machine at a time: %s cannot be done", one.GetAccessMode().GetMode())
		}
		if err := fileSystem(one.GetMount().GetFsType()); err != nil {
			return err
		}
	}
	return nil
}

func fileSystem(name string) error {
	if name == "" || name == "ext4" {
		return nil
	}
	return wrong("the kernel of a virtax machine has ext4, not %q", name)
}

// sized is how many bytes to ask for, in whole MiB, and the most that may be given, or 0.
func sized(asked *csi.CapacityRange) (size, limit uint64, err error) {
	required, most := asked.GetRequiredBytes(), asked.GetLimitBytes()
	if required < 0 || most < 0 || most > 0 && required > most {
		return 0, 0, wrong("no size is at least %d and at most %d", required, most)
	}
	if size = uint64(required); size == 0 {
		size = defaultSize
		if most > 0 {
			size = min(size, uint64(most)/mib*mib)
		}
	}
	size = (max(size, smallest) + mib - 1) / mib * mib
	if most > 0 && size > uint64(most) {
		return 0, 0, status.Errorf(codes.OutOfRange, "a volume of whole MiB, %d at least, does not fit in %d bytes", smallest/mib, most)
	}
	return size, uint64(most), nil
}
