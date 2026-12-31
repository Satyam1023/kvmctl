package vm

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
)

const (
	defaultVCPUs     = 1
	defaultMemoryMiB = 1024
	defaultDiskGiB   = 10

	maxVCPUs     = 32
	minMemoryMiB = 128
	maxMemoryMiB = 65536
	maxDiskGiB   = 1024
)

var (
	nameRe     = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
	snapNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	sshKeyRe   = regexp.MustCompile(`^(ssh-|ecdsa-|sk-)[A-Za-z0-9@.-]+ [A-Za-z0-9+/=]+( [^\r\n]*)?$`)
)

// Service applies validation and state rules on top of a Hypervisor. It is safe for concurrent
// use: operations on the same VM name are serialized, different names run in parallel.
type Service struct {
	hv    Hypervisor
	locks keyedMutex
}

// NewService returns a Service backed by hv.
func NewService(hv Hypervisor) *Service {
	return &Service{hv: hv}
}

// Ping reports whether the hypervisor is reachable.
func (s *Service) Ping(ctx context.Context) error { return s.hv.Ping(ctx) }

// List returns all VMs managed by kvmctl.
func (s *Service) List(ctx context.Context) ([]VM, error) { return s.hv.List(ctx) }

// Get returns one VM.
func (s *Service) Get(ctx context.Context, name string) (VM, error) {
	if err := validateName(name); err != nil {
		return VM{}, notFound(name)
	}
	return s.hv.Get(ctx, name)
}

// Create validates spec, fills in defaults and creates the VM.
func (s *Service) Create(ctx context.Context, spec Spec) (VM, error) {
	spec, err := normalize(spec)
	if err != nil {
		return VM{}, err
	}
	unlock := s.locks.lock(spec.Name)
	defer unlock()

	taken, err := s.hv.Exists(ctx, spec.Name)
	if err != nil {
		return VM{}, err
	}
	if taken {
		return VM{}, fmt.Errorf("vm %q: %w", spec.Name, ErrConflict)
	}
	return s.hv.Create(ctx, spec)
}

// Start powers on a stopped or crashed VM and returns its new state.
func (s *Service) Start(ctx context.Context, name string) (VM, error) {
	unlock, v, err := s.lockAndGet(ctx, name)
	if err != nil {
		return VM{}, err
	}
	defer unlock()
	if err := requireState(v, "start", StateStopped, StateCrashed); err != nil {
		return VM{}, err
	}
	if err := s.hv.Start(ctx, name); err != nil {
		return VM{}, err
	}
	return s.hv.Get(ctx, name)
}

// Stop asks the guest to shut down (ACPI). With force it cuts the power instead.
func (s *Service) Stop(ctx context.Context, name string, force bool) error {
	unlock, v, err := s.lockAndGet(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()
	if force {
		if err := requireState(v, "force stop", StateRunning, StatePaused, StateStopping); err != nil {
			return err
		}
		return s.hv.PowerOff(ctx, name)
	}
	if err := requireState(v, "stop", StateRunning); err != nil {
		return err
	}
	return s.hv.Shutdown(ctx, name)
}

// Reboot asks the guest to reboot.
func (s *Service) Reboot(ctx context.Context, name string) error {
	unlock, v, err := s.lockAndGet(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()
	if err := requireState(v, "reboot", StateRunning); err != nil {
		return err
	}
	return s.hv.Reboot(ctx, name)
}

// Delete removes the VM and everything kvmctl created for it.
func (s *Service) Delete(ctx context.Context, name string) error {
	unlock, _, err := s.lockAndGet(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()
	return s.hv.Delete(ctx, name)
}

// ListSnapshots returns the VM's snapshots.
func (s *Service) ListSnapshots(ctx context.Context, name string) ([]Snapshot, error) {
	unlock, _, err := s.lockAndGet(ctx, name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return s.hv.ListSnapshots(ctx, name)
}

// CreateSnapshot takes a snapshot of the VM.
func (s *Service) CreateSnapshot(ctx context.Context, name, snap, description string) (Snapshot, error) {
	unlock, _, err := s.lockAndGet(ctx, name)
	if err != nil {
		return Snapshot{}, err
	}
	defer unlock()
	if err := validateSnapName(snap); err != nil {
		return Snapshot{}, err
	}
	if len(description) > 1024 {
		return Snapshot{}, invalidf("description longer than 1024 characters")
	}
	return s.hv.CreateSnapshot(ctx, name, snap, description)
}

// RevertSnapshot rolls the VM back to a snapshot.
func (s *Service) RevertSnapshot(ctx context.Context, name, snap string) error {
	unlock, _, err := s.lockAndGet(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()
	if err := validateSnapName(snap); err != nil {
		return err
	}
	return s.hv.RevertSnapshot(ctx, name, snap)
}

// DeleteSnapshot removes a snapshot.
func (s *Service) DeleteSnapshot(ctx context.Context, name, snap string) error {
	unlock, _, err := s.lockAndGet(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()
	if err := validateSnapName(snap); err != nil {
		return err
	}
	return s.hv.DeleteSnapshot(ctx, name, snap)
}

// lockAndGet takes the VM's lock and loads it. On success the caller must call unlock.
func (s *Service) lockAndGet(ctx context.Context, name string) (func(), VM, error) {
	if validateName(name) != nil {
		return nil, VM{}, notFound(name)
	}
	unlock := s.locks.lock(name)
	v, err := s.hv.Get(ctx, name)
	if err != nil {
		unlock()
		return nil, VM{}, err
	}
	return unlock, v, nil
}

func requireState(v VM, action string, allowed ...State) error {
	for _, a := range allowed {
		if v.State == a {
			return nil
		}
	}
	return fmt.Errorf("cannot %s vm %q while it is %s: %w", action, v.Name, v.State, ErrInvalidState)
}

func notFound(name string) error { return fmt.Errorf("vm %q: %w", name, ErrNotFound) }

func validateName(name string) error {
	if !nameRe.MatchString(name) {
		return invalidf("name %q must be a DNS label: lowercase letters, digits and '-', 1-63 characters, starting with a letter", name)
	}
	return nil
}

func validateSnapName(name string) error {
	if !snapNameRe.MatchString(name) {
		return invalidf("snapshot name %q must be 1-64 characters of letters, digits, '.', '_' or '-'", name)
	}
	return nil
}

func normalize(s Spec) (Spec, error) {
	if err := validateName(s.Name); err != nil {
		return s, err
	}
	if s.VCPUs == 0 {
		s.VCPUs = defaultVCPUs
	}
	if s.MemoryMiB == 0 {
		s.MemoryMiB = defaultMemoryMiB
	}
	if s.DiskGiB == 0 {
		s.DiskGiB = defaultDiskGiB
	}
	if s.Start == nil {
		start := true
		s.Start = &start
	}
	switch {
	case s.VCPUs < 1 || s.VCPUs > maxVCPUs:
		return s, invalidf("vcpus must be between 1 and %d", maxVCPUs)
	case s.MemoryMiB < minMemoryMiB || s.MemoryMiB > maxMemoryMiB:
		return s, invalidf("memory_mib must be between %d and %d", minMemoryMiB, maxMemoryMiB)
	case s.DiskGiB < 1 || s.DiskGiB > maxDiskGiB:
		return s, invalidf("disk_gib must be between 1 and %d", maxDiskGiB)
	case strings.ContainsAny(s.Image, "/\\") || s.Image == "." || s.Image == "..":
		return s, invalidf("image must be a volume name in the storage pool, not a path")
	}
	for _, k := range s.SSHKeys {
		if !sshKeyRe.MatchString(k) {
			return s, invalidf("ssh key %q is not an OpenSSH public key", truncate(k, 40))
		}
	}
	return s, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// keyedMutex hands out one mutex per key and forgets it when nobody holds or waits for it.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*refMutex
}

type refMutex struct {
	sync.Mutex
	refs int
}

func (k *keyedMutex) lock(key string) (unlock func()) {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = map[string]*refMutex{}
	}
	m, ok := k.locks[key]
	if !ok {
		m = &refMutex{}
		k.locks[key] = m
	}
	m.refs++
	k.mu.Unlock()

	m.Lock()
	return func() {
		m.Unlock()
		k.mu.Lock()
		m.refs--
		if m.refs == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
}
