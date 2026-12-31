// Package fake is a virtax control plane in memory, for tests. It refuses what spike/plug.sh saw a real one refuse,
// and in the same words where the driver goes by them.
package fake

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/protoadapt"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Alafedoyinsola/virtax-csi/internal/pb/cluster"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/control/disk"
	controlmachine "github.com/Alafedoyinsola/virtax-csi/internal/pb/control/machine"
	"github.com/Alafedoyinsola/virtax-csi/internal/pb/machine"
)

// Virtax is the whole of it.
type Virtax struct {
	mu       sync.Mutex
	made     int
	disks    map[string]*machine.Disk
	machines map[string]*cluster.Placed
	calls    map[string]int
	// Fault is asked after each call that changes something was done, by the call's name. An error it gives is the
	// answer, though the change was made: so an answer gets lost.
	Fault func(call string) error
	// Before is asked before each such call. An error it gives is the answer, and nothing is changed.
	Before func(call string) error
}

// New has nothing in it.
func New() *Virtax {
	return &Virtax{disks: map[string]*machine.Disk{}, machines: map[string]*cluster.Placed{}, calls: map[string]int{}}
}

type disks struct {
	disk.UnimplementedDiskServer
	*Virtax
}

type machines struct {
	controlmachine.UnimplementedMachineServer
	*Virtax
}

// Register serves it.
func (v *Virtax) Register(server *grpc.Server) {
	disk.RegisterDiskServer(server, disks{Virtax: v})
	controlmachine.RegisterMachineServer(server, machines{Virtax: v})
}

// Refusal is an error as virtax gives it: with a message in the details that says what is wrong.
func Refusal(code codes.Code, text string, failure proto.Message) error {
	with, err := status.New(code, text).WithDetails(protoadapt.MessageV1Of(failure))
	if err != nil {
		panic(err)
	}
	return with.Err()
}

// Named is a refusal by its failure's name alone, for one this module has no type of.
func Named(code codes.Code, text, failure string) error {
	refused := status.New(code, text).Proto()
	refused.Details = append(refused.Details, &anypb.Any{TypeUrl: "type.googleapis.com/" + failure})
	return status.FromProto(refused).Err()
}

func (v *Virtax) id(prefix string) string {
	v.made++
	return fmt.Sprintf("%s_%020x", prefix, v.made)
}

func (v *Virtax) before(call string) error {
	v.calls[call]++
	if v.Before != nil {
		return v.Before(call)
	}
	return nil
}

func answer[T proto.Message](v *Virtax, call string, value T) (T, error) {
	if v.Fault != nil {
		if err := v.Fault(call); err != nil {
			var none T
			return none, err
		}
	}
	return proto.Clone(value).(T), nil
}

// Calls is how often a call was made.
func (v *Virtax) Calls(call string) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.calls[call]
}

// AddMachine makes a running machine with a boot disk nobody labelled.
func (v *Virtax) AddMachine(name string, labels map[string]string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	boot := v.addDisk(1<<30, &machine.Described{Name: proto.String(name + "-boot")})
	id := v.id("mch")
	v.machines[id] = &cluster.Placed{
		Id: id, Name: name, Labels: labels, Phase: machine.Phase_PHASE_RUNNING, Wanted: machine.Phase_PHASE_RUNNING,
		Inside: &machine.Inside{Environment: &machine.Environment{Env: map[string]*machine.EnvValue{
			"PASSWORD": {EnvValue: &machine.EnvValue_Value{Value: "secret"}},
		}}},
		Shape: &machine.Shape{Devices: []*machine.Device{
			{Kind: &machine.Device_Block{Block: &machine.BlockDevice{Name: "boot", Disk: boot.GetId()}}},
			{Kind: &machine.Device_Net{Net: &machine.NetDevice{Name: "eth0"}}},
		}},
	}
	return id
}

// Halt stops a machine, or only asks for it when the worker does not answer.
func (v *Virtax) Halt(id string, done bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.machines[id].Wanted = machine.Phase_PHASE_STOPPED
	if done {
		v.machines[id].Phase = machine.Phase_PHASE_STOPPED
	}
}

// Set puts a machine in a phase.
func (v *Virtax) Set(id string, is, wanted machine.Phase) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.machines[id].Phase, v.machines[id].Wanted = is, wanted
}

// Place puts a machine on a server.
func (v *Virtax) Place(id, server string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.machines[id].On = &server
}

// Disks are all there are.
func (v *Virtax) Disks() []*machine.Disk {
	v.mu.Lock()
	defer v.mu.Unlock()
	var all []*machine.Disk
	for _, one := range v.disks {
		all = append(all, proto.Clone(one).(*machine.Disk))
	}
	return all
}

// Holders are the machines that have a disk.
func (v *Virtax) Holders(id string) []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.holders(id)
}

func (v *Virtax) holders(id string) []string {
	var found []string
	for _, one := range v.machines {
		for _, device := range one.GetShape().GetDevices() {
			if device.GetBlock().GetDisk() == id {
				found = append(found, one.GetId())
			}
		}
	}
	return found
}

func (v *Virtax) addDisk(size uint64, as *machine.Described) *machine.Disk {
	made := &machine.Disk{
		Id: v.id("dsk"), Size: size, Ready: true, Name: as.GetName(), Labels: as.GetLabels().GetLabels(),
		Made: timestamppb.New(time.Unix(1_800_000_000+int64(v.made), 0)),
	}
	v.disks[made.GetId()] = made
	return made
}

// Sneak makes a disk just before the call that Before is asked about. Only Before may use it.
func (v *Virtax) Sneak(size uint64, as *machine.Described) string { return v.addDisk(size, as).GetId() }

func (v *Virtax) disk(id string) (*machine.Disk, error) {
	if found := v.disks[id]; found != nil {
		return found, nil
	}
	return nil, Refusal(codes.NotFound, "no such disk", &machine.NoSuchDisk{Disk: id})
}

func (v *Virtax) machine(id string) (*cluster.Placed, error) {
	if found := v.machines[id]; found != nil {
		return found, nil
	}
	return nil, Refusal(codes.NotFound, "no such machine", &machine.NoSuchMachine{Machine: id})
}

func matches(wanted *machine.Matching, name string, labels map[string]string) bool {
	if wanted.GetName() != "" && wanted.GetName() != name {
		return false
	}
	for label, value := range wanted.GetLabels() {
		if labels[label] != value {
			return false
		}
	}
	return true
}

func (d disks) Create(_ context.Context, request *disk.CreateRequest) (*machine.Disk, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.before("Create"); err != nil {
		return nil, err
	}
	return answer(d.Virtax, "Create", d.addDisk(request.GetSize(), request.GetDescribed()))
}

func (d disks) Copy(_ context.Context, request *disk.CopyRequest) (*machine.Disk, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.before("Copy"); err != nil {
		return nil, err
	}
	from, err := d.disk(request.GetDisk())
	if err != nil {
		return nil, err
	}
	return answer(d.Virtax, "Copy", d.addDisk(from.GetSize(), request.GetDescribed()))
}

func (d disks) Grow(_ context.Context, request *disk.GrowRequest) (*machine.Disk, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.before("Grow"); err != nil {
		return nil, err
	}
	found, err := d.disk(request.GetDisk())
	if err != nil {
		return nil, err
	}
	if request.GetSize() < found.GetSize() {
		return nil, Refusal(codes.InvalidArgument, "a disk can't be made smaller", &machine.NotSmaller{Size: found.GetSize()})
	}
	found.Size = request.GetSize()
	return answer(d.Virtax, "Grow", found)
}

func (d disks) Get(_ context.Context, request *disk.GetRequest) (*machine.Disk, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	found, err := d.disk(request.GetDisk())
	if err != nil {
		return nil, err
	}
	return proto.Clone(found).(*machine.Disk), nil
}

func (d disks) Ready(ctx context.Context, request *disk.ReadyRequest) (*machine.Disk, error) {
	return d.Get(ctx, &disk.GetRequest{Disk: request.GetDisk()})
}

func (d disks) List(_ context.Context, request *disk.ListRequest) (*disk.ListAnswer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	found := &disk.ListAnswer{}
	for _, one := range d.disks {
		if matches(request.GetMatching(), one.GetName(), one.GetLabels()) {
			found.Disks = append(found.Disks, proto.Clone(one).(*machine.Disk))
		}
	}
	return found, nil
}

func (d disks) Remove(_ context.Context, request *disk.RemoveRequest) (*disk.RemoveAnswer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.before("Remove"); err != nil {
		return nil, err
	}
	if _, err := d.disk(request.GetDisk()); err != nil {
		return nil, err
	}
	if has := d.holders(request.GetDisk()); len(has) > 0 {
		return nil, Refusal(codes.FailedPrecondition, "a machine has the disk as a block", &machine.DiskInUse{Disk: request.GetDisk(), Machine: has[0]})
	}
	delete(d.disks, request.GetDisk())
	return answer(d.Virtax, "Remove", &disk.RemoveAnswer{Removed: request.GetDisk()})
}

func (m machines) Get(_ context.Context, request *controlmachine.GetRequest) (*cluster.Placed, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	found, err := m.machine(request.GetMachine())
	if err != nil {
		return nil, err
	}
	return proto.Clone(found).(*cluster.Placed), nil
}

func (m machines) List(_ context.Context, request *controlmachine.ListRequest) (*controlmachine.ListAnswer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	found := &controlmachine.ListAnswer{}
	for _, one := range m.machines {
		if request.Disk != nil && !slices.Contains(m.holders(request.GetDisk()), one.GetId()) {
			continue
		}
		if matches(request.GetMatching(), one.GetName(), one.GetLabels()) {
			found.Machines = append(found.Machines, proto.Clone(one).(*cluster.Placed))
		}
	}
	return found, nil
}

func (m machines) Plug(_ context.Context, request *controlmachine.PlugRequest) (*cluster.Placed, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.before("Plug"); err != nil {
		return nil, err
	}
	into, err := m.machine(request.GetMachine())
	if err != nil {
		return nil, err
	}
	block := request.GetDevice().GetBlock()
	if _, err := m.disk(block.GetDisk()); err != nil {
		return nil, err
	}
	for _, device := range into.GetShape().GetDevices() {
		if device.GetBlock().GetName() == block.GetName() || device.GetNet().GetName() == block.GetName() {
			return nil, Refusal(codes.InvalidArgument, "the machine has a block or a net of this name already", &machine.NameInUse{Name: block.GetName()})
		}
	}
	if has := m.holders(block.GetDisk()); len(has) > 0 {
		return nil, Refusal(codes.FailedPrecondition, "a machine has the disk as a block", &machine.DiskInUse{Disk: block.GetDisk(), Machine: has[0]})
	}
	into.Shape.Devices = append(into.Shape.Devices, request.GetDevice())
	return answer(m.Virtax, "Plug", into)
}

func (m machines) Unplug(_ context.Context, request *controlmachine.UnplugRequest) (*cluster.Placed, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.before("Unplug"); err != nil {
		return nil, err
	}
	from, err := m.machine(request.GetMachine())
	if err != nil {
		return nil, err
	}
	for at, device := range from.GetShape().GetDevices() {
		if device.GetBlock().GetName() == request.GetName() || device.GetNet().GetName() == request.GetName() {
			from.Shape.Devices = slices.Delete(from.Shape.Devices, at, at+1)
			return answer(m.Virtax, "Unplug", from)
		}
	}
	return nil, Refusal(codes.NotFound, "the machine has no block or net of this name", &machine.NoSuchDevice{Name: request.GetName()})
}
