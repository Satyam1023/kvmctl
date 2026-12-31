// Package vmtest provides an in-memory vm.Hypervisor for tests.
package vmtest

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/Satyam1023/kvmctl/internal/vm"
)

// Fake is an in-memory Hypervisor. Foreign holds names of domains that exist but were not
// created by kvmctl. Set Err* fields to make the next calls fail.
type Fake struct {
	mu        sync.Mutex
	vms       map[string]*vm.VM
	snapshots map[string][]vm.Snapshot
	Foreign   map[string]bool

	ErrCreate error
	ErrPing   error

	// Calls records every mutating call as "Method name", in order.
	Calls []string
}

// New returns an empty Fake.
func New() *Fake {
	return &Fake{
		vms:       map[string]*vm.VM{},
		snapshots: map[string][]vm.Snapshot{},
		Foreign:   map[string]bool{},
	}
}

// Put stores a VM directly, bypassing Create.
func (f *Fake) Put(v vm.VM) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.vms[v.Name] = &v
}

// SetState changes the state of a stored VM.
func (f *Fake) SetState(name string, s vm.State) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.vms[name].State = s
}

func (f *Fake) record(call, name string) { f.Calls = append(f.Calls, call+" "+name) }

func (f *Fake) get(name string) (*vm.VM, error) {
	v, ok := f.vms[name]
	if !ok {
		return nil, fmt.Errorf("vm %q: %w", name, vm.ErrNotFound)
	}
	return v, nil
}

func (f *Fake) Ping(context.Context) error { return f.ErrPing }

func (f *Fake) List(context.Context) ([]vm.VM, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]vm.VM, 0, len(f.vms))
	for _, v := range f.vms {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (f *Fake) Get(_ context.Context, name string) (vm.VM, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, err := f.get(name)
	if err != nil {
		return vm.VM{}, err
	}
	return *v, nil
}

func (f *Fake) Exists(_ context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.vms[name]
	return ok || f.Foreign[name], nil
}

func (f *Fake) Create(_ context.Context, s vm.Spec) (vm.VM, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("Create", s.Name)
	if f.ErrCreate != nil {
		return vm.VM{}, f.ErrCreate
	}
	state := vm.StateStopped
	if s.Start != nil && *s.Start {
		state = vm.StateRunning
	}
	v := &vm.VM{
		Name: s.Name, UUID: "uuid-" + s.Name, State: state,
		VCPUs: s.VCPUs, MemoryMiB: s.MemoryMiB, DiskGiB: s.DiskGiB, Image: s.Image,
		CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), IPAddresses: []string{},
	}
	f.vms[s.Name] = v
	return *v, nil
}

func (f *Fake) setState(call, name string, s vm.State) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(call, name)
	v, err := f.get(name)
	if err != nil {
		return err
	}
	v.State = s
	return nil
}

func (f *Fake) Start(_ context.Context, name string) error {
	return f.setState("Start", name, vm.StateRunning)
}

func (f *Fake) Shutdown(_ context.Context, name string) error {
	return f.setState("Shutdown", name, vm.StateStopping)
}

func (f *Fake) PowerOff(_ context.Context, name string) error {
	return f.setState("PowerOff", name, vm.StateStopped)
}

func (f *Fake) Reboot(_ context.Context, name string) error {
	return f.setState("Reboot", name, vm.StateRunning)
}

func (f *Fake) Delete(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("Delete", name)
	if _, err := f.get(name); err != nil {
		return err
	}
	delete(f.vms, name)
	delete(f.snapshots, name)
	return nil
}

func (f *Fake) ListSnapshots(_ context.Context, name string) ([]vm.Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.get(name); err != nil {
		return nil, err
	}
	return append([]vm.Snapshot{}, f.snapshots[name]...), nil
}

func (f *Fake) CreateSnapshot(_ context.Context, name, snap, desc string) (vm.Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("CreateSnapshot", name+"/"+snap)
	v, err := f.get(name)
	if err != nil {
		return vm.Snapshot{}, err
	}
	for _, s := range f.snapshots[name] {
		if s.Name == snap {
			return vm.Snapshot{}, fmt.Errorf("snapshot %q: %w", snap, vm.ErrConflict)
		}
	}
	s := vm.Snapshot{Name: snap, Description: desc, State: v.State,
		CreatedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)}
	f.snapshots[name] = append(f.snapshots[name], s)
	return s, nil
}

func (f *Fake) findSnapshot(name, snap string) (int, error) {
	if _, err := f.get(name); err != nil {
		return 0, err
	}
	for i, s := range f.snapshots[name] {
		if s.Name == snap {
			return i, nil
		}
	}
	return 0, fmt.Errorf("snapshot %q: %w", snap, vm.ErrNotFound)
}

func (f *Fake) RevertSnapshot(_ context.Context, name, snap string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("RevertSnapshot", name+"/"+snap)
	i, err := f.findSnapshot(name, snap)
	if err != nil {
		return err
	}
	f.vms[name].State = f.snapshots[name][i].State
	return nil
}

func (f *Fake) DeleteSnapshot(_ context.Context, name, snap string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("DeleteSnapshot", name+"/"+snap)
	i, err := f.findSnapshot(name, snap)
	if err != nil {
		return err
	}
	f.snapshots[name] = append(f.snapshots[name][:i], f.snapshots[name][i+1:]...)
	return nil
}
