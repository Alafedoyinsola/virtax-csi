package broker

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/Alafedoyinsola/virtax-csi/internal/fake"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/cluster"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/control/disk"
	controlmachine "github.com/Alafedoyinsola/virtax-csi/internal/pb/control/machine"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/machine"
	"github.com/Alafedoyinsola/virtax-csi/internal/virtax"
)

// worker says that every call comes from one machine, or from none.
type worker struct {
	cluster.HostedClient
	caller *cluster.Placed
}

func (w *worker) WhoIs(context.Context, *cluster.WhoIsRequest, ...grpc.CallOption) (*cluster.Placed, error) {
	if w.caller == nil {
		return nil, status.Error(codes.NotFound, "no machine on this worker has this address")
	}
	return w.caller, nil
}

func serve(t *testing.T, server *grpc.Server, key string) *virtax.Client {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	client, err := virtax.Dial(listener.Addr().String(), key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return client
}

func of(name string) map[string]string { return map[string]string{virtax.LabelCluster: name} }

func refused(t *testing.T, what string, err error, wanted codes.Code) {
	t.Helper()
	if status.Code(err) != wanted {
		t.Errorf("%s: wanted %s, got %v", what, wanted, err)
	}
}

func TestACallerGetsItsOwnClustersDisksAndMachinesOnly(t *testing.T) {
	v := fake.New()
	mine, theirs := v.AddMachine("mine", of("red")), v.AddMachine("theirs", of("blue"))
	upstream := grpc.NewServer()
	v.Register(upstream)
	direct := serve(t, upstream, "the real key")
	caller := &worker{caller: &cluster.Placed{Id: mine, Labels: of("red")}}
	b := &Broker{API: direct, Worker: caller, Tokens: map[string]string{"red": "r", "blue": "b", "unset": ""}}
	api := serve(t, b.Server(), "r")
	ctx := t.Context()

	// The label of the cluster is the broker's to give.
	own, err := api.Disks.Create(ctx, &disk.CreateRequest{Size: 1, Described: &machine.Described{Labels: &machine.Labels{Labels: of("blue")}}})
	if err != nil || own.GetLabels()[virtax.LabelCluster] != "red" {
		t.Fatalf("%v %v", own, err)
	}
	other, err := direct.Disks.Create(ctx, &disk.CreateRequest{Size: 1, Described: &machine.Described{Labels: &machine.Labels{Labels: of("blue")}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = api.Disks.Get(ctx, &disk.GetRequest{Disk: other.GetId()})
	refused(t, "reading", err, codes.NotFound)
	_, err = api.Disks.Remove(ctx, &disk.RemoveRequest{Disk: other.GetId()})
	refused(t, "removing", err, codes.NotFound)
	_, err = api.Disks.Copy(ctx, &disk.CopyRequest{Disk: other.GetId()})
	refused(t, "copying", err, codes.NotFound)
	_, err = api.Disks.Grow(ctx, &disk.GrowRequest{Disk: other.GetId(), Size: 2})
	refused(t, "growing", err, codes.NotFound)
	_, err = api.Disks.Ready(ctx, &disk.ReadyRequest{Disk: other.GetId()})
	refused(t, "waiting", err, codes.NotFound)
	list, err := api.Disks.List(ctx, &disk.ListRequest{Matching: &machine.Matching{Labels: of("blue")}})
	if err != nil || len(list.GetDisks()) != 1 || list.GetDisks()[0].GetId() != own.GetId() {
		t.Errorf("the list has %v, %v", list, err)
	}

	plug := func(into, what string) error {
		_, err := api.Machines.Plug(ctx, &controlmachine.PlugRequest{Machine: into, Device: &machine.Device{
			Kind: &machine.Device_Block{Block: &machine.BlockDevice{Name: "x", Disk: what}},
		}})
		return err
	}
	refused(t, "plugging into another's machine", plug(theirs, own.GetId()), codes.NotFound)
	refused(t, "plugging another's disk", plug(mine, other.GetId()), codes.NotFound)
	refused(t, "plugging", plug(mine, own.GetId()), codes.OK)
	_, err = api.Machines.Plug(ctx, &controlmachine.PlugRequest{Machine: mine, Device: &machine.Device{
		Kind: &machine.Device_Net{Net: &machine.NetDevice{Name: "eth1"}},
	}})
	refused(t, "plugging a net", err, codes.PermissionDenied)
	_, err = api.Machines.Plug(ctx, &controlmachine.PlugRequest{Machine: mine, Device: &machine.Device{
		Kind: &machine.Device_Block{Block: &machine.BlockDevice{Name: "y", Disk: own.GetId(), MountAt: proto.String("/etc")}},
	}})
	refused(t, "mounting", err, codes.PermissionDenied)
	for name, wanted := range map[string]codes.Code{"boot": codes.NotFound, "eth0": codes.PermissionDenied, "x": codes.OK} {
		_, err = api.Machines.Unplug(ctx, &controlmachine.UnplugRequest{Machine: mine, Name: name})
		refused(t, "unplugging "+name, err, wanted)
	}

	seen, err := api.Machines.Get(ctx, &controlmachine.GetRequest{Machine: mine})
	if err != nil || seen.GetInside() != nil {
		t.Errorf("the caller sees %v, %v", seen, err)
	}
	_, err = api.Machines.Get(ctx, &controlmachine.GetRequest{Machine: theirs})
	refused(t, "reading another's machine", err, codes.NotFound)
	_, err = api.Machines.Remove(ctx, &controlmachine.RemoveRequest{Machine: mine})
	refused(t, "removing a machine", err, codes.Unimplemented)
}

func TestACallerNeedsBothTheTokenAndTheMachine(t *testing.T) {
	v := fake.New()
	upstream := grpc.NewServer()
	v.Register(upstream)
	direct := serve(t, upstream, "the real key")
	caller := &worker{}
	b := &Broker{API: direct, Worker: caller, Tokens: map[string]string{"red": "r", "blue": "b", "unset": ""}}
	red, blue, none, wrong := serve(t, b.Server(), "r"), serve(t, b.Server(), "b"), serve(t, b.Server(), ""), serve(t, b.Server(), "the real key")
	list := func(api *virtax.Client) error {
		_, err := api.Disks.List(t.Context(), &disk.ListRequest{})
		return err
	}
	refused(t, "no machine", list(red), codes.PermissionDenied)
	caller.caller = &cluster.Placed{Id: "mch_1"}
	refused(t, "a machine of no cluster", list(red), codes.PermissionDenied)
	caller.caller = &cluster.Placed{Id: "mch_1", Labels: of("red")}
	refused(t, "the right one", list(red), codes.OK)
	refused(t, "another cluster's token", list(blue), codes.PermissionDenied)
	refused(t, "no token", list(none), codes.PermissionDenied)
	refused(t, "virtax's own key", list(wrong), codes.PermissionDenied)
	caller.caller = &cluster.Placed{Id: "mch_1", Labels: of("unset")}
	refused(t, "a cluster whose token is not set", list(none), codes.PermissionDenied)
}
