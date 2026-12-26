// Package broker stands between a Kubernetes cluster and virtax's API. It runs as a virtax host service, beside the
// machines and not in one, because a machine cannot reach the API, and because the API has one kind of key: whoever
// holds it can remove every machine there is. The broker keeps that key. It speaks the few calls of the API that a CSI
// driver needs, and answers them for the disks and machines of the caller's own Kubernetes cluster only.
//
// A caller has to be a machine that is labelled as one of the cluster, which virtax itself vouches for by the address the
// call comes from, and has to know the cluster's token, because every pod of a node calls from the node's address.
package broker

import (
	"context"
	"crypto/subtle"
	"net"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"k8s.io/klog/v2"

	"github.com/Alafedoyinsola/virtax-csi/internal/pb/cluster"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/control/disk"
	controlmachine "github.com/Alafedoyinsola/virtax-csi/internal/pb/control/machine"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/machine"
	"github.com/Alafedoyinsola/virtax-csi/internal/virtax"
)

// Broker answers for some Kubernetes clusters.
type Broker struct {
	API    *virtax.Client
	Worker cluster.HostedClient // knows which machine has an address
	Tokens map[string]string    // of each Kubernetes cluster, by its name
}

type (
	disks struct {
		disk.UnimplementedDiskServer
		*Broker
	}
	machines struct {
		controlmachine.UnimplementedMachineServer
		*Broker
	}
	callersCluster struct{}
)

// Server has the broker's calls. Every other call of virtax's API is answered with UNIMPLEMENTED.
func (b *Broker) Server() *grpc.Server {
	server := grpc.NewServer(grpc.UnaryInterceptor(b.admit))
	disk.RegisterDiskServer(server, disks{Broker: b})
	controlmachine.RegisterMachineServer(server, machines{Broker: b})
	return server
}

func (b *Broker) admit(ctx context.Context, request any, info *grpc.UnaryServerInfo, handle grpc.UnaryHandler) (any, error) {
	name, caller, err := b.who(ctx)
	if err != nil {
		klog.Warningf("refused %s: %v", info.FullMethod, err)
		return nil, err
	}
	answer, err := handle(context.WithValue(ctx, callersCluster{}, name), request)
	if err != nil {
		klog.Errorf("%s of %s for %s: %v", info.FullMethod, caller, name, err)
	}
	return answer, err
}

func (b *Broker) who(ctx context.Context) (name, caller string, err error) {
	given := ""
	if values := metadata.ValueFromIncomingContext(ctx, "authorization"); len(values) == 1 {
		given = strings.TrimPrefix(values[0], "Bearer ")
	}
	for one, token := range b.Tokens {
		if token != "" && subtle.ConstantTimeCompare([]byte(given), []byte(token)) == 1 {
			name = one
		}
	}
	if name == "" {
		return "", "", status.Error(codes.PermissionDenied, "this is the token of no cluster")
	}
	from, ok := peer.FromContext(ctx)
	if !ok {
		return "", "", status.Error(codes.PermissionDenied, "the caller has no address")
	}
	address, _, err := net.SplitHostPort(from.Addr.String())
	if err != nil {
		return "", "", status.Error(codes.PermissionDenied, "the caller has no address")
	}
	machine, err := b.Worker.WhoIs(ctx, &cluster.WhoIsRequest{Address: address})
	if err != nil {
		if status.Code(err) == codes.Unavailable {
			return "", "", status.Error(codes.Unavailable, "the worker does not say who is calling")
		}
		return "", "", status.Errorf(codes.PermissionDenied, "%s is no machine of this worker", address)
	}
	if machine.GetLabels()[virtax.LabelCluster] != name {
		return "", "", status.Errorf(codes.PermissionDenied, "%s is no machine of the cluster %q", machine.GetId(), name)
	}
	return name, machine.GetId(), nil
}

func clusterOf(ctx context.Context) string {
	name, _ := ctx.Value(callersCluster{}).(string)
	return name
}

// ownDisk refuses a disk of another cluster as one that does not exist, which is all the caller may know of it.
func (b *Broker) ownDisk(ctx context.Context, id string) (*machine.Disk, error) {
	found, err := b.API.Disks.Get(ctx, &disk.GetRequest{Disk: id})
	if err != nil {
		return nil, err
	}
	if name := clusterOf(ctx); name == "" || found.GetLabels()[virtax.LabelCluster] != name {
		return nil, status.Error(codes.NotFound, "no such disk")
	}
	return found, nil
}

func (b *Broker) ownMachine(ctx context.Context, id string) (*cluster.Placed, error) {
	found, err := b.API.Machines.Get(ctx, &controlmachine.GetRequest{Machine: id})
	if err != nil {
		return nil, err
	}
	if name := clusterOf(ctx); name == "" || found.GetLabels()[virtax.LabelCluster] != name {
		return nil, status.Error(codes.NotFound, "no such machine")
	}
	return found, nil
}

// labelled puts the caller's cluster on what it makes, whatever it says itself.
func labelled(ctx context.Context, given *machine.Described) *machine.Described {
	labels := map[string]string{}
	for name, value := range given.GetLabels().GetLabels() {
		labels[name] = value
	}
	labels[virtax.LabelCluster] = clusterOf(ctx)
	return &machine.Described{Name: given.Name, Labels: &machine.Labels{Labels: labels}, Tags: given.Tags}
}

// matching narrows a list to the caller's cluster.
func matching(ctx context.Context, given *machine.Matching) *machine.Matching {
	labels := map[string]string{}
	for name, value := range given.GetLabels() {
		labels[name] = value
	}
	labels[virtax.LabelCluster] = clusterOf(ctx)
	narrowed := &machine.Matching{Labels: labels, Tags: given.GetTags()}
	if given != nil {
		narrowed.Name = given.Name
	}
	return narrowed
}

// seen is what a driver may know of a machine: not its command, nor its variables, which may hold secrets.
func seen(of *cluster.Placed) *cluster.Placed {
	shape := &machine.Shape{}
	for _, device := range of.GetShape().GetDevices() {
		if device.GetBlock() != nil {
			shape.Devices = append(shape.Devices, device)
		}
	}
	return &cluster.Placed{
		Id: of.GetId(), Name: of.GetName(), Labels: of.GetLabels(), Shape: shape,
		Phase: of.GetPhase(), Wanted: of.GetWanted(), On: of.On, Waiting: of.Waiting,
	}
}

func (d disks) Create(ctx context.Context, request *disk.CreateRequest) (*machine.Disk, error) {
	if request.Described == nil {
		request.Described = &machine.Described{}
	}
	return d.API.Disks.Create(ctx, &disk.CreateRequest{Size: request.GetSize(), Described: labelled(ctx, request.GetDescribed())})
}

func (d disks) Copy(ctx context.Context, request *disk.CopyRequest) (*machine.Disk, error) {
	if _, err := d.ownDisk(ctx, request.GetDisk()); err != nil {
		return nil, err
	}
	if request.Described == nil {
		request.Described = &machine.Described{}
	}
	return d.API.Disks.Copy(ctx, &disk.CopyRequest{Disk: request.GetDisk(), Described: labelled(ctx, request.GetDescribed())})
}

func (d disks) Grow(ctx context.Context, request *disk.GrowRequest) (*machine.Disk, error) {
	if _, err := d.ownDisk(ctx, request.GetDisk()); err != nil {
		return nil, err
	}
	return d.API.Disks.Grow(ctx, request)
}

func (d disks) Get(ctx context.Context, request *disk.GetRequest) (*machine.Disk, error) {
	return d.ownDisk(ctx, request.GetDisk())
}

func (d disks) Ready(ctx context.Context, request *disk.ReadyRequest) (*machine.Disk, error) {
	if _, err := d.ownDisk(ctx, request.GetDisk()); err != nil {
		return nil, err
	}
	return d.API.Disks.Ready(ctx, request)
}

func (d disks) Remove(ctx context.Context, request *disk.RemoveRequest) (*disk.RemoveAnswer, error) {
	if _, err := d.ownDisk(ctx, request.GetDisk()); err != nil {
		return nil, err
	}
	return d.API.Disks.Remove(ctx, request)
}

func (d disks) List(ctx context.Context, request *disk.ListRequest) (*disk.ListAnswer, error) {
	return d.API.Disks.List(ctx, &disk.ListRequest{
		Frozen: request.Frozen, Unused: request.Unused, Matching: matching(ctx, request.GetMatching()),
	})
}

func (m machines) Get(ctx context.Context, request *controlmachine.GetRequest) (*cluster.Placed, error) {
	found, err := m.ownMachine(ctx, request.GetMachine())
	if err != nil {
		return nil, err
	}
	return seen(found), nil
}

func (m machines) List(ctx context.Context, request *controlmachine.ListRequest) (*controlmachine.ListAnswer, error) {
	answer, err := m.API.Machines.List(ctx, &controlmachine.ListRequest{
		Disk: request.Disk, Matching: matching(ctx, request.GetMatching()),
	})
	if err != nil {
		return nil, err
	}
	narrowed := &controlmachine.ListAnswer{}
	for _, one := range answer.GetMachines() {
		narrowed.Machines = append(narrowed.Machines, seen(one))
	}
	return narrowed, nil
}

func (m machines) Plug(ctx context.Context, request *controlmachine.PlugRequest) (*cluster.Placed, error) {
	block := request.GetDevice().GetBlock()
	if block == nil || block.MountAt != nil {
		return nil, status.Error(codes.PermissionDenied, "only a disk may be plugged in, and nothing mounted")
	}
	if _, err := m.ownMachine(ctx, request.GetMachine()); err != nil {
		return nil, err
	}
	if _, err := m.ownDisk(ctx, block.GetDisk()); err != nil {
		return nil, err
	}
	answer, err := m.API.Machines.Plug(ctx, request)
	if err != nil {
		return nil, err
	}
	return seen(answer), nil
}

func (m machines) Unplug(ctx context.Context, request *controlmachine.UnplugRequest) (*cluster.Placed, error) {
	found, err := m.ownMachine(ctx, request.GetMachine())
	if err != nil {
		return nil, err
	}
	// Only what a driver plugged in: neither the disk a machine boots from nor its nets.
	for _, device := range found.GetShape().GetDevices() {
		if net := device.GetNet(); net != nil && net.GetName() == request.GetName() {
			return nil, status.Error(codes.PermissionDenied, "this is no disk")
		}
		if block := device.GetBlock(); block != nil && block.GetName() == request.GetName() {
			if _, err := m.ownDisk(ctx, block.GetDisk()); err != nil {
				return nil, err
			}
		}
	}
	answer, err := m.API.Machines.Unplug(ctx, request)
	if err != nil {
		return nil, err
	}
	return seen(answer), nil
}
