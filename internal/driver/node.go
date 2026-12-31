package driver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Alafedoyinsola/virtax-csi/internal/host"
	"github.com/Alafedoyinsola/virtax-csi/internal/mirror"
)

// blockFile is the name of a raw volume's device in its staging directory.
const blockFile = "device"

// Machine is what Node does to the machine it runs in. host.Host is the real one.
type Machine interface {
	Device(ctx context.Context, serial string) (string, error)
	Mounted(path string) (device string, err error)
	Same(path string) (others []string, err error)
	Format(device, path, fileSystem string, options []string) error
	Grow(device, path string) error
	Bind(from, to string, device bool, options []string) error
	Remove(path string) error
	Unmount(path string) error
	Usage(path string) (host.Usage, error)
}

// Mirrors makes the mirrored volumes with a half on this node usable here. mirror.Agent is the real one.
type Mirrors interface {
	Take(ctx context.Context, name string) (device string, err error)
	Release(ctx context.Context, name string) error
}

// Node mounts what the controller plugged in. It runs on every node, and never calls virtax: it needs no key.
type Node struct {
	csi.UnimplementedNodeServer
	ID      string
	Most    int
	Machine Machine
	Mirrors Mirrors       // nil when the node's kernel cannot keep a half
	Waits   time.Duration // for a disk to show up
	locks   locks
}

func (n *Node) NodeGetInfo(context.Context, *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	labels := map[string]string{TopologyNode: n.ID}
	if n.Mirrors != nil {
		labels[TopologyMirrors] = "yes" // and no label is no: Kubernetes refuses a node whose label changes its value
	}
	return &csi.NodeGetInfoResponse{
		NodeId: n.ID, MaxVolumesPerNode: int64(n.Most), AccessibleTopology: &csi.Topology{Segments: labels},
	}, nil
}

func (n *Node) NodeGetCapabilities(context.Context, *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	answer := &csi.NodeGetCapabilitiesResponse{}
	for _, can := range []csi.NodeServiceCapability_RPC_Type{
		csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
		csi.NodeServiceCapability_RPC_EXPAND_VOLUME,
		csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
		csi.NodeServiceCapability_RPC_SINGLE_NODE_MULTI_WRITER,
	} {
		answer.Capabilities = append(answer.Capabilities, &csi.NodeServiceCapability{
			Type: &csi.NodeServiceCapability_Rpc{Rpc: &csi.NodeServiceCapability_RPC{Type: can}},
		})
	}
	return answer, nil
}

func failed(doing string, err error) error {
	return status.Errorf(codes.Internal, "%s: %v", doing, err)
}

func (n *Node) device(ctx context.Context, volume string, publish map[string]string) (string, error) {
	if name, ok := mirror.NameOf(volume); ok {
		return n.mirrored(ctx, volume, name)
	}
	number := publish[SerialKey]
	if number == "" {
		number = Serial(volume)
	}
	ctx, stop := context.WithTimeout(ctx, n.Waits)
	defer stop()
	device, err := n.Machine.Device(ctx, number)
	if err != nil {
		return "", status.Errorf(codes.NotFound, "looking for %s: %v", volume, err)
	}
	return device, nil
}

func (n *Node) mirrored(ctx context.Context, volume, name string) (string, error) {
	if n.Mirrors == nil {
		return "", status.Error(codes.FailedPrecondition, "this node keeps no halves of mirrored volumes")
	}
	// Longer than for a disk: the first time, both halves have to be made blank and joined.
	ctx, stop := context.WithTimeout(ctx, 3*n.Waits)
	defer stop()
	device, err := n.Mirrors.Take(ctx, name)
	if err != nil {
		return "", status.Errorf(codes.Unavailable, "taking %s: %v", volume, err)
	}
	return device, nil
}

func (n *Node) NodeStageVolume(ctx context.Context, request *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	id, path := request.GetVolumeId(), request.GetStagingTargetPath()
	if id == "" || path == "" {
		return nil, wrong("a volume and a staging path have to be given")
	}
	if err := supported([]*csi.VolumeCapability{request.GetVolumeCapability()}); err != nil {
		return nil, err
	}
	release, ok := n.locks.take(id)
	if !ok {
		return nil, busy(id)
	}
	defer release()
	device, err := n.device(ctx, id, request.GetPublishContext())
	if err != nil {
		return nil, err
	}
	raw := request.GetVolumeCapability().GetBlock() != nil
	if raw {
		path = filepath.Join(path, blockFile)
	}
	on, err := n.Machine.Mounted(path)
	if err != nil {
		return nil, failed("reading the mounts", err)
	}
	if on != "" && (raw || on == device) {
		return &csi.NodeStageVolumeResponse{}, nil
	}
	if on != "" {
		return nil, status.Errorf(codes.Internal, "%s has %s mounted, not %s", path, on, device)
	}
	if raw {
		err = n.Machine.Bind(device, path, true, nil)
	} else {
		err = n.Machine.Format(device, path, "ext4", request.GetVolumeCapability().GetMount().GetMountFlags())
	}
	if err != nil {
		return nil, failed("mounting "+id, err)
	}
	return &csi.NodeStageVolumeResponse{}, nil
}

func (n *Node) NodeUnstageVolume(ctx context.Context, request *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	id, path := request.GetVolumeId(), request.GetStagingTargetPath()
	if id == "" || path == "" {
		return nil, wrong("a volume and a staging path have to be given")
	}
	release, ok := n.locks.take(id)
	if !ok {
		return nil, busy(id)
	}
	defer release()
	// virtax takes a disk out while files are open on it, so it must be unmounted, and written out, before this
	// answers: only then does Kubernetes have the controller unplug it.
	on, err := n.Machine.Mounted(path)
	if err != nil {
		return nil, failed("reading the mounts", err)
	}
	if on != "" {
		// A file system. The name of a raw volume's file could be that of a file in it, which is not ours to touch.
		err = n.Machine.Unmount(path)
	} else {
		err = n.Machine.Remove(filepath.Join(path, blockFile))
	}
	if err != nil {
		return nil, failed("unmounting "+id, err)
	}
	if name, ok := mirror.NameOf(id); ok && n.Mirrors != nil {
		if err := n.Mirrors.Release(ctx, name); err != nil {
			return nil, failed("letting go of "+id, err)
		}
	}
	return &csi.NodeUnstageVolumeResponse{}, nil
}

func (n *Node) NodePublishVolume(_ context.Context, request *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	id, from, to := request.GetVolumeId(), request.GetStagingTargetPath(), request.GetTargetPath()
	if id == "" || to == "" {
		return nil, wrong("a volume and a target path have to be given")
	}
	if err := supported([]*csi.VolumeCapability{request.GetVolumeCapability()}); err != nil {
		return nil, err
	}
	if from == "" {
		return nil, status.Error(codes.FailedPrecondition, "the volume has to be staged first")
	}
	release, ok := n.locks.take(id)
	if !ok {
		return nil, busy(id)
	}
	defer release()
	raw := request.GetVolumeCapability().GetBlock() != nil
	if raw {
		from = filepath.Join(from, blockFile)
	}
	staged, err := n.Machine.Mounted(from)
	if err != nil {
		return nil, failed("reading the mounts", err)
	}
	if staged == "" {
		return nil, status.Errorf(codes.FailedPrecondition, "%s is not staged at %s", id, from)
	}
	on, err := n.Machine.Mounted(to)
	if err != nil {
		return nil, failed("reading the mounts", err)
	}
	if on != "" {
		return &csi.NodePublishVolumeResponse{}, nil
	}
	if request.GetVolumeCapability().GetAccessMode().GetMode() == csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER {
		// Asked of the kernel and not remembered, so that it holds after this program was started again.
		others, err := n.Machine.Same(from)
		if err != nil {
			return nil, failed("reading the mounts", err)
		}
		if len(others) > 0 {
			return nil, status.Errorf(codes.FailedPrecondition, "%s is for one pod, and is at %s", id, others[0])
		}
	}
	options := request.GetVolumeCapability().GetMount().GetMountFlags()
	if request.GetReadonly() {
		options = append([]string{"ro"}, options...)
	}
	if err := n.Machine.Bind(from, to, raw, options); err != nil {
		return nil, failed("mounting "+id+" for the pod", err)
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

func (n *Node) NodeUnpublishVolume(_ context.Context, request *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	id, path := request.GetVolumeId(), request.GetTargetPath()
	if id == "" || path == "" {
		return nil, wrong("a volume and a target path have to be given")
	}
	release, ok := n.locks.take(id)
	if !ok {
		return nil, busy(id)
	}
	defer release()
	if err := n.Machine.Remove(path); err != nil {
		return nil, failed("unmounting "+id+" from the pod", err)
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

func (n *Node) NodeExpandVolume(ctx context.Context, request *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	id, path := request.GetVolumeId(), request.GetVolumePath()
	if id == "" || path == "" {
		return nil, wrong("a volume and its path have to be given")
	}
	release, ok := n.locks.take(id)
	if !ok {
		return nil, busy(id)
	}
	defer release()
	if _, err := n.usage(path); err != nil {
		return nil, err
	}
	if request.GetVolumeCapability().GetBlock() == nil {
		device, err := n.device(ctx, id, nil)
		if err != nil {
			return nil, err
		}
		if err := n.Machine.Grow(device, path); err != nil {
			return nil, failed("growing the file system of "+id, err)
		}
	}
	return &csi.NodeExpandVolumeResponse{CapacityBytes: request.GetCapacityRange().GetRequiredBytes()}, nil
}

func (n *Node) usage(path string) (host.Usage, error) {
	on, err := n.Machine.Mounted(path)
	if err != nil {
		return host.Usage{}, failed("reading the mounts", err)
	}
	if on == "" {
		return host.Usage{}, status.Errorf(codes.NotFound, "no volume is mounted at %s", path)
	}
	usage, err := n.Machine.Usage(path)
	if errors.Is(err, os.ErrNotExist) {
		return usage, status.Errorf(codes.NotFound, "nothing is at %s", path)
	}
	if err != nil {
		return usage, failed("reading "+path, err)
	}
	return usage, nil
}

func (n *Node) NodeGetVolumeStats(_ context.Context, request *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	if request.GetVolumeId() == "" || request.GetVolumePath() == "" {
		return nil, wrong("a volume and its path have to be given")
	}
	has, err := n.usage(request.GetVolumePath())
	if err != nil {
		return nil, err
	}
	answer := &csi.NodeGetVolumeStatsResponse{Usage: []*csi.VolumeUsage{
		{Unit: csi.VolumeUsage_BYTES, Total: has.Bytes, Used: has.Used, Available: has.Free},
	}}
	if has.Files > 0 {
		answer.Usage = append(answer.Usage, &csi.VolumeUsage{
			Unit: csi.VolumeUsage_INODES, Total: has.Files, Used: has.FilesUsed, Available: has.FilesFree,
		})
	}
	return answer, nil
}
