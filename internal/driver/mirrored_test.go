package driver

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"

	"github.com/Alafedoyinsola/virtax-csi/internal/fake"
	"github.com/Alafedoyinsola/virtax-csi/internal/mirror"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/machine"
	"github.com/Alafedoyinsola/virtax-csi/internal/virtax"
)

// startMirrored has node-1 and node-2 on one server, and node-3 on another.
func startMirrored(t *testing.T) (*fake.Virtax, *Controller, *fake.Mirrors) {
	v, c := start(t)
	for name, server := range map[string]string{"node-1": "wrk_1", "node-2": "wrk_1", "node-3": "wrk_2"} {
		v.Place(v.AddMachine(name, map[string]string{virtax.LabelCluster: here}), server)
	}
	store := &fake.Mirrors{}
	c.Mirrors, c.Able = store, func(context.Context) ([]string, error) { return []string{"node-1", "node-2", "node-3"}, nil }
	return v, c, store
}

// halvesOf leaves out the disks that the machines started from.
func halvesOf(v *fake.Virtax) []*machine.Disk {
	return slices.DeleteFunc(v.Disks(), func(one *machine.Disk) bool { return one.GetLabels()[labelKind] != kindHalf })
}

func askMirrored(name, node string) *csi.CreateVolumeRequest {
	request := ask(name, gib)
	request.Parameters = map[string]string{ParameterMirrored: "true"}
	request.AccessibilityRequirements = &csi.TopologyRequirement{Preferred: []*csi.Topology{{Segments: map[string]string{TopologyNode: node}}}}
	return request
}

func nodesOf(volume *csi.Volume) []string {
	var nodes []string
	for _, one := range volume.GetAccessibleTopology() {
		nodes = append(nodes, one.GetSegments()[TopologyNode])
	}
	return nodes
}

func TestAMirroredVolumeIsOnTwoServers(t *testing.T) {
	v, c, store := startMirrored(t)
	one := create(t, c, askMirrored("a", "node-2"))
	if got := nodesOf(one); !slices.Equal(got, []string{"node-2", "node-3"}) {
		t.Fatal(got)
	}
	if again := create(t, c, askMirrored("a", "node-1")); again.GetVolumeId() != one.GetVolumeId() || len(halvesOf(v)) != 2 {
		t.Fatalf("%s and %s, on %d disks", one.GetVolumeId(), again.GetVolumeId(), len(halvesOf(v)))
	}
	for _, half := range halvesOf(v) {
		if half.GetSize() <= gib {
			t.Fatalf("a half has %d bytes, and no room for more than the data", half.GetSize())
		}
	}
	two := create(t, c, askMirrored("b", "node-3"))
	if got := nodesOf(two); !slices.Equal(got, []string{"node-3", "node-1"}) {
		t.Fatal(got) // node-1 has fewer halves than node-2
	}
	all, _ := store.List(t.Context())
	if len(all) != 2 || all[0].Spec.Number == all[1].Spec.Number {
		t.Fatal("two mirrors have the same number")
	}
	c.Able = func(context.Context) ([]string, error) { return []string{"node-1", "node-2"}, nil }
	_, err := c.CreateVolume(t.Context(), askMirrored("c", "node-1"))
	code(t, err, codes.ResourceExhausted)
	if len(halvesOf(v)) != 4 {
		t.Fatal("a volume that cannot be left a disk")
	}
}

func TestAMirroredVolumeIsUsedOnOneNodeAtATime(t *testing.T) {
	v, c, store := startMirrored(t)
	made := create(t, c, askMirrored("a", "node-1"))
	id := made.GetVolumeId()
	name, _ := mirror.NameOf(id)
	if err := publish(c, id, "node-1"); err != nil {
		t.Fatal(err)
	}
	for _, half := range halvesOf(v) {
		if len(v.Holders(half.GetId())) != 1 {
			t.Fatal("a half is not plugged in")
		}
	}
	code(t, publish(c, id, "node-3"), codes.FailedPrecondition)
	code(t, publish(c, id, "node-2"), codes.FailedPrecondition) // it has no half
	code(t, publish(c, id, "node-9"), codes.NotFound)
	unpublish := func(node string) {
		t.Helper()
		if _, err := c.ControllerUnpublishVolume(t.Context(), &csi.ControllerUnpublishVolumeRequest{VolumeId: id, NodeId: node}); err != nil {
			t.Fatal(err)
		}
	}
	unpublish("node-3") // a late call for the other node changes nothing
	if m, _ := store.Get(t.Context(), name); m.Status.Primary != "node-1" {
		t.Fatal(m.Status.Primary)
	}
	unpublish("node-1")
	mirror.Change(t.Context(), store, name, func(m *mirror.Mirror) error { m.Status.Made = true; return m.Claim("node-3") })
	code(t, publish(c, id, "node-1"), codes.Unavailable) // it is out of date
	if err := publish(c, id, "node-3"); err != nil {
		t.Fatal(err)
	}
}

func TestAMirroredVolumeOutlivesANodeThatIsGone(t *testing.T) {
	v, c, store := startMirrored(t)
	id := create(t, c, askMirrored("a", "node-1")).GetVolumeId()
	name, _ := mirror.NameOf(id)
	machines, err := c.Machines(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, one := range machines {
		if one.GetName() == "node-3" {
			v.Set(one.GetId(), machine.Phase_PHASE_STOPPED, machine.Phase_PHASE_STOPPED)
		}
	}
	code(t, publish(c, id, "node-1"), codes.Unavailable) // the halves were never joined
	mirror.Change(t.Context(), store, name, func(m *mirror.Mirror) error { m.Status.Made = true; return nil })
	if err := publish(c, id, "node-1"); err != nil {
		t.Fatal(err)
	}
}

func TestTheNodesLetGoBeforeTheHalvesAreRemoved(t *testing.T) {
	v, c, store := startMirrored(t)
	id := create(t, c, askMirrored("a", "node-1")).GetVolumeId()
	name, _ := mirror.NameOf(id)
	if err := publish(c, id, "node-1"); err != nil {
		t.Fatal(err)
	}
	remove := func(ctx context.Context) error {
		_, err := c.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: id})
		return err
	}
	code(t, remove(t.Context()), codes.FailedPrecondition)
	mirror.Change(t.Context(), store, name, func(m *mirror.Mirror) error { m.Status.Primary = ""; return nil })
	ctx, stop := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer stop()
	code(t, remove(ctx), codes.DeadlineExceeded)
	if len(halvesOf(v)) != 2 {
		t.Fatal("a half was removed while its node had it")
	}
	code(t, publish(c, id, "node-1"), codes.NotFound)
	_, err := c.CreateVolume(t.Context(), askMirrored("a", "node-1"))
	code(t, err, codes.Aborted)
	mirror.Change(t.Context(), store, name, func(m *mirror.Mirror) error {
		m.Status.Halves = map[string]mirror.Seen{"node-1": {Gone: true}, "node-3": {Gone: true}}
		return nil
	})
	for range 2 { // the second time there is nothing left to do
		if err := remove(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if all, _ := store.List(t.Context()); len(halvesOf(v))+len(all) != 0 {
		t.Fatal("something is left")
	}
}

func TestWhatAMirroredVolumeCannotDo(t *testing.T) {
	_, c, _ := startMirrored(t)
	id := create(t, c, askMirrored("a", "node-1")).GetVolumeId()
	_, err := c.ControllerExpandVolume(t.Context(), &csi.ControllerExpandVolumeRequest{VolumeId: id, CapacityRange: &csi.CapacityRange{RequiredBytes: 2 * gib}})
	code(t, err, codes.FailedPrecondition)
	_, err = c.CreateSnapshot(t.Context(), &csi.CreateSnapshotRequest{Name: "s", SourceVolumeId: id})
	code(t, err, codes.FailedPrecondition)
	listed, err := c.ListVolumes(t.Context(), &csi.ListVolumesRequest{})
	if err != nil || len(listed.GetEntries()) != 1 || listed.GetEntries()[0].GetVolume().GetVolumeId() != id {
		t.Fatal(listed, err)
	}
	c.Mirrors = nil
	_, err = c.CreateVolume(t.Context(), askMirrored("b", "node-1"))
	code(t, err, codes.InvalidArgument)
}
