package driver

import (
	"context"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-test/v5/pkg/sanity"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Alafedoyinsola/virtax-csi/internal/fake"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/machine"
	"github.com/Alafedoyinsola/virtax-csi/internal/virtax"
)

const here = "test"

func start(t *testing.T) (*fake.Virtax, *Controller) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	v, server := fake.New(), grpc.NewServer()
	v.Register(server)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	api, err := virtax.Dial(listener.Addr().String(), "key")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { api.Close() })
	return v, &Controller{API: api, Cluster: here, Most: 3}
}

func mode(of csi.VolumeCapability_AccessMode_Mode) *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: of},
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "ext4"}},
	}
}

var once = mode(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)

func ask(name string, size int64) *csi.CreateVolumeRequest {
	return &csi.CreateVolumeRequest{
		Name: name, CapacityRange: &csi.CapacityRange{RequiredBytes: size}, VolumeCapabilities: []*csi.VolumeCapability{once},
	}
}

func create(t *testing.T, c *Controller, request *csi.CreateVolumeRequest) *csi.Volume {
	t.Helper()
	made, err := c.CreateVolume(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	return made.GetVolume()
}

func publish(c *Controller, volume, node string) error {
	_, err := c.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		VolumeId: volume, NodeId: node, VolumeCapability: once,
	})
	return err
}

func code(t *testing.T, err error, wanted codes.Code) {
	t.Helper()
	if got := status.Code(err); got != wanted {
		t.Fatalf("wanted %s, got %s: %v", wanted, got, err)
	}
}

// The suite of the CSI project itself, against the driver and a fake virtax.
func TestSanity(t *testing.T) {
	v, c := start(t)
	c.Most = 24
	v.AddMachine("node-1", nil)
	directory := t.TempDir()
	socket := filepath.Join(directory, "csi.sock")
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	node := &Node{ID: "node-1", Most: 24, Machine: &fake.Machine{Virtax: v, Name: "node-1"}, Waits: time.Second}
	go func() { served <- Serve(ctx, "unix://"+socket, c, node) }()
	t.Cleanup(func() {
		stop()
		<-served
	})
	config := sanity.NewTestConfig()
	config.Address = "unix://" + socket
	config.TargetPath = filepath.Join(directory, "target")
	config.StagingPath = filepath.Join(directory, "staging")
	config.TestNodeVolumeAttachLimit = false
	sanity.Test(t, config)
}

func TestAnAnswerThatGotLostMakesNoSecondDisk(t *testing.T) {
	v, c := start(t)
	lost := true
	v.Fault = func(call string) error {
		if call == "Create" && lost {
			lost = false
			return fake.Named(codes.Unavailable, "the change may or may not have been made", virtax.OutcomeUnknown)
		}
		return nil
	}
	_, err := c.CreateVolume(t.Context(), ask("a", gib))
	code(t, err, codes.Unavailable)
	create(t, c, ask("a", gib))
	if all := v.Disks(); len(all) != 1 {
		t.Fatalf("%d disks", len(all))
	}
}

func TestTwoControllersAgreeOnTheOlderDisk(t *testing.T) {
	v, c := start(t)
	labels := map[string]string{virtax.LabelCluster: here, labelKind: kindVolume, labelKey: key(here, kindVolume, "a")}
	older := ""
	v.Before = func(call string) error {
		// After this controller looked for the disk, and before it makes one, another controller makes it.
		if call == "Create" {
			older = v.Sneak(gib, described("a", labels))
		}
		return nil
	}
	if got := create(t, c, ask("a", gib)); got.GetVolumeId() != older {
		t.Fatalf("got %s, the older is %s", got.GetVolumeId(), older)
	}
	if all := v.Disks(); len(all) != 1 {
		t.Fatalf("%d disks are left", len(all))
	}
}

func TestACopyIsGrownThoughTheDriverDiedInBetween(t *testing.T) {
	v, c := start(t)
	origin := create(t, c, ask("origin", gib))
	v.Before = func(call string) error {
		if call == "Grow" {
			return status.Error(codes.Unavailable, "the driver is gone")
		}
		return nil
	}
	request := ask("copy", 3*gib)
	request.VolumeContentSource = &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Volume{
		Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: origin.GetVolumeId()},
	}}
	_, err := c.CreateVolume(t.Context(), request)
	code(t, err, codes.Unavailable)
	v.Before = nil
	if made := create(t, c, request); made.GetCapacityBytes() != 3*gib {
		t.Fatalf("the copy has %d bytes", made.GetCapacityBytes())
	}
	if all := v.Disks(); len(all) != 2 {
		t.Fatalf("%d disks", len(all))
	}
	_, err = c.CreateVolume(t.Context(), ask("copy", 3*gib))
	code(t, err, codes.AlreadyExists)
}

func TestADiskIsOnlyTakenFromAMachineThatIsSurelyStopped(t *testing.T) {
	v, c := start(t)
	first, second := v.AddMachine("node-1", nil), v.AddMachine("node-2", nil)
	id := create(t, c, ask("a", gib)).GetVolumeId()
	if err := publish(c, id, "node-1"); err != nil {
		t.Fatal(err)
	}
	code(t, publish(c, id, "node-2"), codes.FailedPrecondition)
	v.Halt(first, false) // asked to stop, and perhaps still writing
	code(t, publish(c, id, "node-2"), codes.FailedPrecondition)
	v.Halt(first, true)
	if err := publish(c, id, "node-2"); err != nil {
		t.Fatal(err)
	}
	if has := v.Holders(id); !slices.Equal(has, []string{second}) {
		t.Fatalf("%v have it", has)
	}
	// Kubernetes gets round to the first node only now. That must not take the disk from the second.
	if _, err := c.ControllerUnpublishVolume(t.Context(), &csi.ControllerUnpublishVolumeRequest{VolumeId: id, NodeId: "node-1"}); err != nil {
		t.Fatal(err)
	}
	if has := v.Holders(id); !slices.Equal(has, []string{second}) {
		t.Fatalf("%v have it after the late call", has)
	}
}

func TestPluggingWaitsForAWorkerToLetGo(t *testing.T) {
	v, c := start(t)
	v.AddMachine("node-1", nil)
	id := create(t, c, ask("a", gib)).GetVolumeId()
	left := 3
	v.Before = func(call string) error {
		if call == "Plug" && left > 0 {
			left--
			return fake.Refusal(codes.FailedPrecondition, "another worker has not let the disk go yet", &machine.DiskNotLetGo{Disk: id})
		}
		return nil
	}
	if err := publish(c, id, "node-1"); err != nil {
		t.Fatal(err)
	}
	if v.Calls("Plug") != 4 {
		t.Fatalf("%d calls", v.Calls("Plug"))
	}
}

func TestAMachineGetsNoMoreDisksThanItShows(t *testing.T) {
	v, c := start(t)
	v.AddMachine("node-1", nil)
	for _, name := range []string{"a", "b", "c"} {
		if err := publish(c, create(t, c, ask(name, gib)).GetVolumeId(), "node-1"); err != nil {
			t.Fatal(err)
		}
	}
	code(t, publish(c, create(t, c, ask("d", gib)).GetVolumeId(), "node-1"), codes.ResourceExhausted)
}

func TestDisksOfOthersAreLeftAlone(t *testing.T) {
	v, c := start(t)
	v.AddMachine("node-1", nil)
	boot := v.Disks()[0].GetId()
	_, err := c.DeleteVolume(t.Context(), &csi.DeleteVolumeRequest{VolumeId: boot})
	code(t, err, codes.FailedPrecondition)
	_, err = c.ControllerUnpublishVolume(t.Context(), &csi.ControllerUnpublishVolumeRequest{VolumeId: boot, NodeId: "node-1"})
	code(t, err, codes.FailedPrecondition)
	snapshot, err := c.CreateSnapshot(t.Context(), &csi.CreateSnapshotRequest{
		Name: "s", SourceVolumeId: create(t, c, ask("a", gib)).GetVolumeId(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.DeleteVolume(t.Context(), &csi.DeleteVolumeRequest{VolumeId: snapshot.GetSnapshot().GetSnapshotId()})
	code(t, err, codes.FailedPrecondition)
}

func TestTwoMachinesOfOneNameAreNoNode(t *testing.T) {
	v, c := start(t)
	v.AddMachine("node-1", nil)
	v.AddMachine("node-1", nil)
	code(t, publish(c, create(t, c, ask("a", gib)).GetVolumeId(), "node-1"), codes.FailedPrecondition)
}

func TestManyNodesAtOnceAreRefused(t *testing.T) {
	_, c := start(t)
	request := ask("a", gib)
	request.VolumeCapabilities = []*csi.VolumeCapability{mode(csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER)}
	_, err := c.CreateVolume(t.Context(), request)
	code(t, err, codes.InvalidArgument)
}

// A file called like the driver's own in a volume's root must outlive the unmounting.
func TestUnstagingAFileSystemTouchesNoFileInIt(t *testing.T) {
	v, c := start(t)
	v.AddMachine("node-1", nil)
	id := create(t, c, ask("a", gib)).GetVolumeId()
	if err := publish(c, id, "node-1"); err != nil {
		t.Fatal(err)
	}
	inside := &fake.Machine{Virtax: v, Name: "node-1"}
	n := &Node{ID: "node-1", Machine: inside, Waits: time.Second}
	path := t.TempDir()
	if _, err := n.NodeStageVolume(t.Context(), &csi.NodeStageVolumeRequest{VolumeId: id, StagingTargetPath: path, VolumeCapability: once}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.NodeUnstageVolume(t.Context(), &csi.NodeUnstageVolumeRequest{VolumeId: id, StagingTargetPath: path}); err != nil {
		t.Fatal(err)
	}
	for _, did := range inside.Did {
		if strings.HasPrefix(did, "remove") {
			t.Fatal(did)
		}
	}
}

func TestASerialNumberIsNeverCutOff(t *testing.T) {
	if got := serial("dsk_8f10af0ea460fdbdf677"); got != "8f10af0ea460fdbdf677" {
		t.Fatal(got)
	}
	one, two := serial("dsk_8f10af0ea460fdbdf677aa"), serial("dsk_8f10af0ea460fdbdf677bb")
	if one == two || len(one) > longestSerial || len(two) > longestSerial {
		t.Fatal(one, two)
	}
}

func TestFencingTakesTheVolumesAndNothingElse(t *testing.T) {
	v, c := start(t)
	id := v.AddMachine("node-1", map[string]string{virtax.LabelCluster: here})
	for _, name := range []string{"a", "b"} {
		if err := publish(c, create(t, c, ask(name, gib)).GetVolumeId(), "node-1"); err != nil {
			t.Fatal(err)
		}
	}
	v.Halt(id, true)
	all, err := c.Machines(t.Context())
	if err != nil || len(all) != 1 {
		t.Fatal(all, err)
	}
	after, err := c.Fence(t.Context(), all[0])
	if err != nil {
		t.Fatal(err)
	}
	if left := blocks(after.GetShape()); len(left) != 1 || left["boot"] == "" {
		t.Fatal(left)
	}
	// Kubernetes may still try to give the dead node a volume.
	code(t, publish(c, create(t, c, ask("a", gib)).GetVolumeId(), "node-1"), codes.Unavailable)
}
