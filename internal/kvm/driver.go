// Package kvm implements vm.Hypervisor on top of libvirt, using the pure-Go RPC client
// github.com/digitalocean/go-libvirt (no cgo).
package kvm

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sort"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"
	"github.com/digitalocean/go-libvirt/socket/dialers"

	"github.com/Satyam1023/kvmctl/internal/cloudinit"
	"github.com/Satyam1023/kvmctl/internal/vm"
)

// client is the subset of *golibvirt.Libvirt the driver uses. Declaring it lets unit tests
// substitute a fake.
type client interface {
	ConnectGetLibVersion() (uint64, error)
	ConnectListAllDomains(NeedResults int32, Flags golibvirt.ConnectListAllDomainsFlags) ([]golibvirt.Domain, uint32, error)
	DomainLookupByName(Name string) (golibvirt.Domain, error)
	DomainGetMetadata(Dom golibvirt.Domain, Type int32, URI golibvirt.OptString, Flags golibvirt.DomainModificationImpact) (string, error)
	DomainGetInfo(Dom golibvirt.Domain) (uint8, uint64, uint64, uint16, uint64, error)
	DomainInterfaceAddresses(Dom golibvirt.Domain, Source uint32, Flags uint32) ([]golibvirt.DomainInterface, error)
	DomainDefineXML(XML string) (golibvirt.Domain, error)
	DomainUndefineFlags(Dom golibvirt.Domain, Flags golibvirt.DomainUndefineFlagsValues) error
	DomainCreate(Dom golibvirt.Domain) error
	DomainShutdown(Dom golibvirt.Domain) error
	DomainDestroy(Dom golibvirt.Domain) error
	DomainReboot(Dom golibvirt.Domain, Flags golibvirt.DomainRebootFlagValues) error
	DomainSnapshotCreateXML(Dom golibvirt.Domain, XMLDesc string, Flags uint32) (golibvirt.DomainSnapshot, error)
	DomainListAllSnapshots(Dom golibvirt.Domain, NeedResults int32, Flags uint32) ([]golibvirt.DomainSnapshot, int32, error)
	DomainSnapshotLookupByName(Dom golibvirt.Domain, Name string, Flags uint32) (golibvirt.DomainSnapshot, error)
	DomainSnapshotGetXMLDesc(Snap golibvirt.DomainSnapshot, Flags uint32) (string, error)
	DomainRevertToSnapshot(Snap golibvirt.DomainSnapshot, Flags uint32) error
	DomainSnapshotDelete(Snap golibvirt.DomainSnapshot, Flags golibvirt.DomainSnapshotDeleteFlags) error
	StoragePoolLookupByName(Name string) (golibvirt.StoragePool, error)
	StorageVolLookupByName(Pool golibvirt.StoragePool, Name string) (golibvirt.StorageVol, error)
	StorageVolGetXMLDesc(Vol golibvirt.StorageVol, Flags uint32) (string, error)
	StorageVolGetPath(Vol golibvirt.StorageVol) (string, error)
	StorageVolCreateXML(Pool golibvirt.StoragePool, XML string, Flags golibvirt.StorageVolCreateFlags) (golibvirt.StorageVol, error)
	StorageVolUpload(Vol golibvirt.StorageVol, r io.Reader, Offset, Length uint64, Flags golibvirt.StorageVolUploadFlags) error
	StorageVolDelete(Vol golibvirt.StorageVol, Flags golibvirt.StorageVolDeleteFlags) error
}

// Config selects where VMs live.
type Config struct {
	Pool    string // storage pool for disks and seed ISOs, e.g. "default"
	Network string // libvirt network for the NIC, e.g. "default"
	Logger  *slog.Logger
}

// Driver is a vm.Hypervisor backed by libvirt.
type Driver struct {
	c   client
	cfg Config
	log *slog.Logger
	now func() time.Time
}

var _ vm.Hypervisor = (*Driver)(nil)

// New returns a Driver using an already-connected client.
func New(c client, cfg Config) *Driver {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Driver{c: c, cfg: cfg, log: log, now: time.Now}
}

// Dial connects to libvirtd's local unix socket (qemu:///system).
func Dial(socketPath string) (*golibvirt.Libvirt, error) {
	l := golibvirt.NewWithDialer(dialers.NewLocal(
		dialers.WithSocket(socketPath), dialers.WithLocalTimeout(5*time.Second)))
	if err := l.ConnectToURI(golibvirt.QEMUSystem); err != nil {
		var opErr *net.OpError
		if errors.As(err, &opErr) {
			return nil, fmt.Errorf("connect to libvirt at %s (is libvirtd running and are you in the libvirt group?): %w", socketPath, err)
		}
		return nil, fmt.Errorf("connect to libvirt: %w", err)
	}
	return l, nil
}

// ---- vm.Hypervisor ----

func (d *Driver) Ping(context.Context) error {
	_, err := d.c.ConnectGetLibVersion()
	return err
}

func (d *Driver) List(context.Context) ([]vm.VM, error) {
	doms, _, err := d.c.ConnectListAllDomains(1,
		golibvirt.ConnectListDomainsActive|golibvirt.ConnectListDomainsInactive)
	if err != nil {
		return nil, fmt.Errorf("list domains: %w", err)
	}
	out := []vm.VM{}
	for _, dom := range doms {
		meta, ok, err := d.meta(dom)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		v, err := d.describe(dom, meta)
		if err != nil {
			// The domain may have been deleted between list and describe.
			if isCode(err, golibvirt.ErrNoDomain) {
				continue
			}
			return nil, err
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (d *Driver) Get(_ context.Context, name string) (vm.VM, error) {
	dom, meta, err := d.lookupOwned(name)
	if err != nil {
		return vm.VM{}, err
	}
	return d.describe(dom, meta)
}

func (d *Driver) Exists(_ context.Context, name string) (bool, error) {
	_, err := d.c.DomainLookupByName(name)
	switch {
	case err == nil:
		return true, nil
	case isCode(err, golibvirt.ErrNoDomain):
		return false, nil
	default:
		return false, fmt.Errorf("lookup domain %q: %w", name, err)
	}
}

// Create makes the disk (and seed) volumes, defines the domain and optionally starts it. Every
// step that creates something pushes an undo; if a later step fails the undos run in reverse.
func (d *Driver) Create(ctx context.Context, spec vm.Spec) (_ vm.VM, err error) {
	pool, err := d.c.StoragePoolLookupByName(d.cfg.Pool)
	if err != nil {
		return vm.VM{}, fmt.Errorf("storage pool %q: %w", d.cfg.Pool, err)
	}
	diskBytes := uint64(spec.DiskGiB) << 30

	var base *baseImage
	if spec.Image != "" {
		b, err := d.baseImage(pool, spec.Image)
		if err != nil {
			return vm.VM{}, err
		}
		if b.CapacityBytes > diskBytes {
			return vm.VM{}, fmt.Errorf("%w: disk_gib %d is smaller than image %q (%d GiB)",
				vm.ErrInvalid, spec.DiskGiB, spec.Image, (b.CapacityBytes+(1<<30)-1)>>30)
		}
		base = &b
	}

	var undo []func()
	defer func() {
		if err == nil {
			return
		}
		for i := len(undo) - 1; i >= 0; i-- {
			undo[i]()
		}
	}()

	diskName := spec.Name + "-disk.qcow2"
	volXML, err := buildDiskVolumeXML(diskName, diskBytes, base)
	if err != nil {
		return vm.VM{}, err
	}
	diskVol, err := d.createVolume(pool, diskName, volXML)
	if err != nil {
		return vm.VM{}, err
	}
	undo = append(undo, func() { d.deleteVolume(diskVol) })
	volumes := []string{diskName}
	diskPath, err := d.c.StorageVolGetPath(diskVol)
	if err != nil {
		return vm.VM{}, fmt.Errorf("path of volume %q: %w", diskName, err)
	}

	seedPath := ""
	if spec.Image != "" {
		seedName := spec.Name + "-seed.iso"
		seedVol, err := d.createSeed(pool, seedName, spec)
		if seedVol != nil {
			undo = append(undo, func() { d.deleteVolume(*seedVol) })
		}
		if err != nil {
			return vm.VM{}, err
		}
		volumes = append(volumes, seedName)
		if seedPath, err = d.c.StorageVolGetPath(*seedVol); err != nil {
			return vm.VM{}, fmt.Errorf("path of volume %q: %w", seedName, err)
		}
	}

	domXML, err := buildDomainXML(domainParams{
		Name: spec.Name, VCPUs: spec.VCPUs, MemoryMiB: spec.MemoryMiB,
		Network: d.cfg.Network, DiskPath: diskPath, SeedPath: seedPath,
		Meta: instanceMeta{Image: spec.Image, DiskGiB: spec.DiskGiB,
			CreatedAt: d.now().UTC().Format(time.RFC3339), Volumes: volumes},
	})
	if err != nil {
		return vm.VM{}, err
	}
	dom, err := d.c.DomainDefineXML(domXML)
	if err != nil {
		if isCode(err, golibvirt.ErrDomExist) {
			return vm.VM{}, fmt.Errorf("vm %q: %w", spec.Name, vm.ErrConflict)
		}
		return vm.VM{}, fmt.Errorf("define domain: %w", err)
	}
	undo = append(undo, func() {
		if err := d.c.DomainUndefineFlags(dom, golibvirt.DomainUndefineNvram); err != nil {
			d.log.Error("rollback: undefine domain", "vm", spec.Name, "err", err)
		}
	})

	if spec.Start != nil && *spec.Start {
		if err := d.c.DomainCreate(dom); err != nil {
			return vm.VM{}, fmt.Errorf("start domain: %w", err)
		}
		undo = append(undo, func() { _ = d.c.DomainDestroy(dom) })
	}

	d.log.InfoContext(ctx, "vm created", "vm", spec.Name, "image", spec.Image, "volumes", volumes)
	return d.Get(ctx, spec.Name)
}

func (d *Driver) Start(_ context.Context, name string) error {
	return d.act(name, "start", d.c.DomainCreate)
}

func (d *Driver) Shutdown(_ context.Context, name string) error {
	return d.act(name, "shutdown", d.c.DomainShutdown)
}

func (d *Driver) PowerOff(_ context.Context, name string) error {
	return d.act(name, "power off", d.c.DomainDestroy)
}

func (d *Driver) Reboot(_ context.Context, name string) error {
	return d.act(name, "reboot", func(dom golibvirt.Domain) error {
		return d.c.DomainReboot(dom, golibvirt.DomainRebootDefault)
	})
}

// Delete powers the VM off, undefines it (with its snapshot metadata) and deletes the volumes
// recorded in its metadata. It never touches volumes it didn't create, such as the base image.
func (d *Driver) Delete(ctx context.Context, name string) error {
	dom, meta, err := d.lookupOwned(name)
	if err != nil {
		return err
	}
	if err := d.c.DomainDestroy(dom); err != nil && !isCode(err, golibvirt.ErrOperationInvalid) {
		return fmt.Errorf("power off %q: %w", name, err)
	}
	if err := d.c.DomainUndefineFlags(dom, golibvirt.DomainUndefineManagedSave|
		golibvirt.DomainUndefineSnapshotsMetadata|golibvirt.DomainUndefineNvram); err != nil {
		return fmt.Errorf("undefine %q: %w", name, err)
	}
	pool, err := d.c.StoragePoolLookupByName(d.cfg.Pool)
	if err != nil {
		return fmt.Errorf("storage pool %q: %w", d.cfg.Pool, err)
	}
	for _, v := range meta.Volumes {
		vol, err := d.c.StorageVolLookupByName(pool, v)
		if isCode(err, golibvirt.ErrNoStorageVol) {
			continue
		}
		if err != nil {
			return fmt.Errorf("lookup volume %q: %w", v, err)
		}
		if err := d.c.StorageVolDelete(vol, golibvirt.StorageVolDeleteNormal); err != nil {
			return fmt.Errorf("delete volume %q: %w", v, err)
		}
	}
	d.log.InfoContext(ctx, "vm deleted", "vm", name, "volumes", meta.Volumes)
	return nil
}

func (d *Driver) ListSnapshots(_ context.Context, name string) ([]vm.Snapshot, error) {
	dom, _, err := d.lookupOwned(name)
	if err != nil {
		return nil, err
	}
	snaps, _, err := d.c.DomainListAllSnapshots(dom, 1, 0)
	if err != nil {
		return nil, fmt.Errorf("list snapshots of %q: %w", name, err)
	}
	out := make([]vm.Snapshot, 0, len(snaps))
	for _, s := range snaps {
		snap, err := d.describeSnapshot(s)
		if err != nil {
			return nil, err
		}
		out = append(out, snap)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (d *Driver) CreateSnapshot(ctx context.Context, name, snapName, description string) (vm.Snapshot, error) {
	dom, meta, err := d.lookupOwned(name)
	if err != nil {
		return vm.Snapshot{}, err
	}
	if _, err := d.c.DomainSnapshotLookupByName(dom, snapName, 0); err == nil {
		return vm.Snapshot{}, fmt.Errorf("snapshot %q: %w", snapName, vm.ErrConflict)
	} else if !isCode(err, golibvirt.ErrNoDomainSnapshot) {
		return vm.Snapshot{}, fmt.Errorf("lookup snapshot %q: %w", snapName, err)
	}
	x, err := buildSnapshotXML(snapName, description, len(meta.Volumes) > 1)
	if err != nil {
		return vm.Snapshot{}, err
	}
	s, err := d.c.DomainSnapshotCreateXML(dom, x, 0)
	if err != nil {
		return vm.Snapshot{}, fmt.Errorf("create snapshot %q of %q: %w", snapName, name, err)
	}
	d.log.InfoContext(ctx, "snapshot created", "vm", name, "snapshot", snapName)
	return d.describeSnapshot(s)
}

func (d *Driver) RevertSnapshot(ctx context.Context, name, snapName string) error {
	s, err := d.lookupSnapshot(name, snapName)
	if err != nil {
		return err
	}
	if err := d.c.DomainRevertToSnapshot(s, 0); err != nil {
		return fmt.Errorf("revert %q to %q: %w", name, snapName, err)
	}
	d.log.InfoContext(ctx, "snapshot reverted", "vm", name, "snapshot", snapName)
	return nil
}

func (d *Driver) DeleteSnapshot(ctx context.Context, name, snapName string) error {
	s, err := d.lookupSnapshot(name, snapName)
	if err != nil {
		return err
	}
	if err := d.c.DomainSnapshotDelete(s, 0); err != nil {
		return fmt.Errorf("delete snapshot %q of %q: %w", snapName, name, err)
	}
	d.log.InfoContext(ctx, "snapshot deleted", "vm", name, "snapshot", snapName)
	return nil
}

// ---- helpers ----

// lookupOwned finds a domain and returns ErrNotFound unless kvmctl created it.
func (d *Driver) lookupOwned(name string) (golibvirt.Domain, instanceMeta, error) {
	dom, err := d.c.DomainLookupByName(name)
	if isCode(err, golibvirt.ErrNoDomain) {
		return dom, instanceMeta{}, fmt.Errorf("vm %q: %w", name, vm.ErrNotFound)
	}
	if err != nil {
		return dom, instanceMeta{}, fmt.Errorf("lookup domain %q: %w", name, err)
	}
	meta, ok, err := d.meta(dom)
	if err != nil {
		return dom, instanceMeta{}, err
	}
	if !ok {
		return dom, instanceMeta{}, fmt.Errorf("vm %q: %w", name, vm.ErrNotFound)
	}
	return dom, meta, nil
}

// meta returns the kvmctl metadata of dom; ok is false if the domain isn't ours.
func (d *Driver) meta(dom golibvirt.Domain) (instanceMeta, bool, error) {
	s, err := d.c.DomainGetMetadata(dom, int32(golibvirt.DomainMetadataElement),
		golibvirt.OptString{metadataNS}, golibvirt.DomainAffectCurrent)
	if isCode(err, golibvirt.ErrNoDomainMetadata) {
		return instanceMeta{}, false, nil
	}
	if err != nil {
		return instanceMeta{}, false, fmt.Errorf("read metadata of %q: %w", dom.Name, err)
	}
	m, err := parseMeta(s)
	if err != nil {
		return instanceMeta{}, false, err
	}
	return m, true, nil
}

func (d *Driver) describe(dom golibvirt.Domain, meta instanceMeta) (vm.VM, error) {
	state, maxMemKiB, _, vcpus, _, err := d.c.DomainGetInfo(dom)
	if err != nil {
		return vm.VM{}, fmt.Errorf("info for %q: %w", dom.Name, err)
	}
	v := vm.VM{
		Name: dom.Name, UUID: formatUUID(dom.UUID), State: mapState(golibvirt.DomainState(state)),
		VCPUs: int(vcpus), MemoryMiB: int(maxMemKiB / 1024), DiskGiB: meta.DiskGiB,
		Image: meta.Image, CreatedAt: meta.createdAt(), IPAddresses: []string{},
	}
	if v.State == vm.StateRunning {
		// DHCP leases from the libvirt network; empty until the guest has booted far enough.
		ifaces, err := d.c.DomainInterfaceAddresses(dom, uint32(golibvirt.DomainInterfaceAddressesSrcLease), 0)
		if err == nil {
			for _, ifc := range ifaces {
				for _, a := range ifc.Addrs {
					v.IPAddresses = append(v.IPAddresses, a.Addr)
				}
			}
		}
	}
	return v, nil
}

func (d *Driver) act(name, what string, fn func(golibvirt.Domain) error) error {
	dom, _, err := d.lookupOwned(name)
	if err != nil {
		return err
	}
	if err := fn(dom); err != nil {
		if isCode(err, golibvirt.ErrOperationInvalid) {
			return fmt.Errorf("%s %q: %v: %w", what, name, err, vm.ErrInvalidState)
		}
		return fmt.Errorf("%s %q: %w", what, name, err)
	}
	return nil
}

func (d *Driver) baseImage(pool golibvirt.StoragePool, name string) (baseImage, error) {
	vol, err := d.c.StorageVolLookupByName(pool, name)
	if isCode(err, golibvirt.ErrNoStorageVol) {
		return baseImage{}, fmt.Errorf("%w: image %q not found in storage pool %q", vm.ErrInvalid, name, d.cfg.Pool)
	}
	if err != nil {
		return baseImage{}, fmt.Errorf("lookup image %q: %w", name, err)
	}
	x, err := d.c.StorageVolGetXMLDesc(vol, 0)
	if err != nil {
		return baseImage{}, fmt.Errorf("describe image %q: %w", name, err)
	}
	return parseVolumeXML(x)
}

func (d *Driver) createVolume(pool golibvirt.StoragePool, name, x string) (golibvirt.StorageVol, error) {
	vol, err := d.c.StorageVolCreateXML(pool, x, 0)
	if isCode(err, golibvirt.ErrStorageVolExist) {
		return vol, fmt.Errorf("volume %q already exists in pool %q: %w", name, d.cfg.Pool, vm.ErrConflict)
	}
	if err != nil {
		return vol, fmt.Errorf("create volume %q: %w", name, err)
	}
	return vol, nil
}

// createSeed builds the cloud-init ISO and uploads it into a new raw volume. If the volume was
// created, it is returned even on error so the caller can undo it.
func (d *Driver) createSeed(pool golibvirt.StoragePool, name string, spec vm.Spec) (*golibvirt.StorageVol, error) {
	iso, err := cloudinit.SeedISO(cloudinit.Config{
		InstanceID: fmt.Sprintf("%s-%d", spec.Name, d.now().Unix()),
		Hostname:   spec.Name,
		SSHKeys:    spec.SSHKeys,
	})
	if err != nil {
		return nil, err
	}
	x, err := buildRawVolumeXML(name, uint64(len(iso)))
	if err != nil {
		return nil, err
	}
	vol, err := d.createVolume(pool, name, x)
	if err != nil {
		return nil, err
	}
	if err := d.c.StorageVolUpload(vol, bytes.NewReader(iso), 0, uint64(len(iso)), 0); err != nil {
		return &vol, fmt.Errorf("upload seed ISO: %w", err)
	}
	return &vol, nil
}

func (d *Driver) deleteVolume(vol golibvirt.StorageVol) {
	if err := d.c.StorageVolDelete(vol, golibvirt.StorageVolDeleteNormal); err != nil {
		d.log.Error("rollback: delete volume", "volume", vol.Name, "err", err)
	}
}

func (d *Driver) lookupSnapshot(name, snapName string) (golibvirt.DomainSnapshot, error) {
	dom, _, err := d.lookupOwned(name)
	if err != nil {
		return golibvirt.DomainSnapshot{}, err
	}
	s, err := d.c.DomainSnapshotLookupByName(dom, snapName, 0)
	if isCode(err, golibvirt.ErrNoDomainSnapshot) {
		return s, fmt.Errorf("snapshot %q of vm %q: %w", snapName, name, vm.ErrNotFound)
	}
	if err != nil {
		return s, fmt.Errorf("lookup snapshot %q: %w", snapName, err)
	}
	return s, nil
}

func (d *Driver) describeSnapshot(s golibvirt.DomainSnapshot) (vm.Snapshot, error) {
	x, err := d.c.DomainSnapshotGetXMLDesc(s, 0)
	if err != nil {
		return vm.Snapshot{}, fmt.Errorf("describe snapshot %q: %w", s.Name, err)
	}
	si, created, err := parseSnapshotXML(x)
	if err != nil {
		return vm.Snapshot{}, err
	}
	return vm.Snapshot{Name: si.Name, Description: si.Description,
		State: mapSnapshotState(si.State), CreatedAt: created}, nil
}

func mapState(s golibvirt.DomainState) vm.State {
	switch s {
	case golibvirt.DomainRunning, golibvirt.DomainBlocked:
		return vm.StateRunning
	case golibvirt.DomainShutoff:
		return vm.StateStopped
	case golibvirt.DomainPaused:
		return vm.StatePaused
	case golibvirt.DomainShutdown:
		return vm.StateStopping
	case golibvirt.DomainCrashed:
		return vm.StateCrashed
	case golibvirt.DomainPmsuspended:
		return vm.StateSuspended
	}
	return vm.StateUnknown
}

func mapSnapshotState(s string) vm.State {
	switch s {
	case "running", "blocked":
		return vm.StateRunning
	case "shutoff", "disk-snapshot":
		return vm.StateStopped
	case "paused":
		return vm.StatePaused
	case "crashed":
		return vm.StateCrashed
	case "pmsuspended":
		return vm.StateSuspended
	}
	return vm.StateUnknown
}

func formatUUID(u golibvirt.UUID) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

func isCode(err error, code golibvirt.ErrorNumber) bool {
	var lerr golibvirt.Error
	return errors.As(err, &lerr) && lerr.Code == uint32(code)
}

func xmlUnmarshal(s string, v any) error { return xml.Unmarshal([]byte(s), v) }
