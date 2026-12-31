// Package vm holds the domain model and the business rules for managing virtual machines.
// It knows nothing about libvirt or HTTP; those live behind the Hypervisor interface and in
// package api.
package vm

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// State is the coarse power state of a VM.
type State string

const (
	StateRunning   State = "running"
	StateStopped   State = "stopped"
	StatePaused    State = "paused"
	StateStopping  State = "stopping"
	StateCrashed   State = "crashed"
	StateSuspended State = "suspended"
	StateUnknown   State = "unknown"
)

// VM is what the API returns for one virtual machine.
type VM struct {
	Name        string    `json:"name"`
	UUID        string    `json:"uuid"`
	State       State     `json:"state"`
	VCPUs       int       `json:"vcpus"`
	MemoryMiB   int       `json:"memory_mib"`
	DiskGiB     int       `json:"disk_gib"`
	Image       string    `json:"image,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	IPAddresses []string  `json:"ip_addresses"`
}

// Spec is a request to create a VM. Zero values are replaced by defaults in Service.Create.
type Spec struct {
	Name      string   `json:"name"`
	VCPUs     int      `json:"vcpus"`
	MemoryMiB int      `json:"memory_mib"`
	DiskGiB   int      `json:"disk_gib"`
	Image     string   `json:"image"`
	SSHKeys   []string `json:"ssh_keys"`
	Start     *bool    `json:"start"`
}

// Snapshot is a point-in-time copy of a VM's disk (and memory, if it was running).
type Snapshot struct {
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	State       State     `json:"state"`
	CreatedAt   time.Time `json:"created_at"`
}

// Hypervisor is everything the service needs from the virtualization layer.
//
// Implementations must only expose VMs they created: Get, List and the actions return
// ErrNotFound for any other domain. Exists is the one exception — it reports whether the name
// is taken by any domain at all, so Create can refuse to collide with hand-made VMs.
type Hypervisor interface {
	Ping(ctx context.Context) error
	List(ctx context.Context) ([]VM, error)
	Get(ctx context.Context, name string) (VM, error)
	Exists(ctx context.Context, name string) (bool, error)
	// Create builds every resource for the VM, or none of them: on error it undoes its own work.
	Create(ctx context.Context, spec Spec) (VM, error)
	Start(ctx context.Context, name string) error
	Shutdown(ctx context.Context, name string) error
	PowerOff(ctx context.Context, name string) error
	Reboot(ctx context.Context, name string) error
	// Delete powers the VM off if needed, removes its definition, snapshots and volumes.
	Delete(ctx context.Context, name string) error

	ListSnapshots(ctx context.Context, vm string) ([]Snapshot, error)
	CreateSnapshot(ctx context.Context, vm, name, description string) (Snapshot, error)
	RevertSnapshot(ctx context.Context, vm, name string) error
	DeleteSnapshot(ctx context.Context, vm, name string) error
}

// Sentinel errors. Wrap them with fmt.Errorf("...: %w", ErrX) to add detail; callers match with
// errors.Is.
var (
	ErrNotFound     = errors.New("not found")
	ErrConflict     = errors.New("already exists")
	ErrInvalid      = errors.New("invalid argument")
	ErrInvalidState = errors.New("invalid state for this action")
)

// invalidf returns an ErrInvalid with a readable message.
func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}
