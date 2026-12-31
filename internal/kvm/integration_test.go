//go:build integration

package kvm

// Integration tests against a real libvirtd (qemu:///system).
//
//	go test -tags integration -v ./internal/kvm/
//
// Needs: libvirtd running, the "default" pool and network, and the user in the libvirt group.
// Every resource is named kvmctl-it-*, and the test removes all of them, pass or fail.

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	golibvirt "github.com/digitalocean/go-libvirt"

	"github.com/Satyam1023/kvmctl/internal/vm"
)

const itPrefix = "kvmctl-it-"

func dialIT(t *testing.T) (*golibvirt.Libvirt, *Driver) {
	t.Helper()
	sock := os.Getenv("KVMCTL_LIBVIRT_SOCKET")
	if sock == "" {
		sock = "/var/run/libvirt/libvirt-sock"
	}
	lv, err := Dial(sock)
	if err != nil {
		t.Skipf("libvirt not available: %v", err)
	}
	t.Cleanup(func() { lv.Disconnect() })
	return lv, New(lv, Config{Pool: "default", Network: "default"})
}

// cleanupIT removes anything left over from this or an earlier failed run.
func cleanupIT(t *testing.T, lv *golibvirt.Libvirt, d *Driver) {
	t.Helper()
	ctx := context.Background()
	vms, _ := d.List(ctx)
	for _, v := range vms {
		if strings.HasPrefix(v.Name, itPrefix) {
			if err := d.Delete(ctx, v.Name); err != nil {
				t.Logf("cleanup %s: %v", v.Name, err)
			}
		}
	}
	pool, err := lv.StoragePoolLookupByName("default")
	if err != nil {
		return
	}
	_ = lv.StoragePoolRefresh(pool, 0)
	vols, _, _ := lv.StoragePoolListAllVolumes(pool, 1, 0)
	for _, vol := range vols {
		if strings.HasPrefix(vol.Name, itPrefix) {
			_ = lv.StorageVolDelete(vol, 0)
		}
	}
}

func TestIntegrationLifecycle(t *testing.T) {
	lv, d := dialIT(t)
	cleanupIT(t, lv, d)
	t.Cleanup(func() { cleanupIT(t, lv, d) })
	ctx := context.Background()

	// A tiny empty qcow2 stands in for a cloud image, so the test downloads nothing. It won't
	// boot an OS, but QEMU runs it, which is all the lifecycle needs.
	pool, err := lv.StoragePoolLookupByName("default")
	if err != nil {
		t.Fatal(err)
	}
	baseName := itPrefix + "base.qcow2"
	baseXML, _ := buildDiskVolumeXML(baseName, 1<<30, nil)
	if _, err := lv.StorageVolCreateXML(pool, baseXML, 0); err != nil {
		t.Fatalf("create base volume: %v", err)
	}

	svc := vm.NewService(d)
	name := itPrefix + "vm1"
	start := true
	created, err := svc.Create(ctx, vm.Spec{Name: name, MemoryMiB: 256, DiskGiB: 2,
		Image: baseName, SSHKeys: []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample it@kvmctl"}, Start: &start})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.State != vm.StateRunning || created.DiskGiB != 2 || created.Image != baseName || created.UUID == "" {
		t.Errorf("created = %+v", created)
	}

	// Same name again must conflict, and must not damage the first VM's volumes.
	if _, err := svc.Create(ctx, vm.Spec{Name: name}); !errors.Is(err, vm.ErrConflict) {
		t.Errorf("duplicate create: err = %v, want ErrConflict", err)
	}

	snap, err := svc.CreateSnapshot(ctx, name, "s1", "running snapshot")
	if err != nil {
		t.Fatalf("CreateSnapshot (running): %v", err)
	}
	if snap.Name != "s1" || snap.State != vm.StateRunning {
		t.Errorf("snapshot = %+v", snap)
	}

	if err := svc.Stop(ctx, name, true); err != nil {
		t.Fatalf("force stop: %v", err)
	}
	if v, _ := svc.Get(ctx, name); v.State != vm.StateStopped {
		t.Errorf("after force stop state = %q", v.State)
	}

	if err := svc.RevertSnapshot(ctx, name, "s1"); err != nil {
		t.Fatalf("RevertSnapshot: %v", err)
	}
	waitState(t, svc, name, vm.StateRunning)

	snaps, err := svc.ListSnapshots(ctx, name)
	if err != nil || len(snaps) != 1 {
		t.Errorf("ListSnapshots = %v, %v", snaps, err)
	}
	if err := svc.DeleteSnapshot(ctx, name, "s1"); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}

	if err := svc.Delete(ctx, name); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := svc.Get(ctx, name); !errors.Is(err, vm.ErrNotFound) {
		t.Errorf("Get after delete: err = %v", err)
	}
	for _, v := range []string{name + "-disk.qcow2", name + "-seed.iso"} {
		if _, err := lv.StorageVolLookupByName(pool, v); !isCode(err, golibvirt.ErrNoStorageVol) {
			t.Errorf("volume %s still exists after delete (err %v)", v, err)
		}
	}
	if _, err := lv.StorageVolLookupByName(pool, baseName); err != nil {
		t.Errorf("base image was deleted: %v", err)
	}
}

func TestIntegrationForeignDomainsUntouched(t *testing.T) {
	lv, d := dialIT(t)
	ctx := context.Background()
	doms, _, err := lv.ConnectListAllDomains(1, golibvirt.ConnectListDomainsActive|golibvirt.ConnectListDomainsInactive)
	if err != nil {
		t.Fatal(err)
	}
	for _, dom := range doms {
		if _, ok, _ := d.meta(dom); ok {
			continue
		}
		if _, err := d.Get(ctx, dom.Name); !errors.Is(err, vm.ErrNotFound) {
			t.Errorf("foreign domain %q visible: err = %v", dom.Name, err)
		}
		if exists, _ := d.Exists(ctx, dom.Name); !exists {
			t.Errorf("Exists(%q) = false for a real domain", dom.Name)
		}
	}
}

func waitState(t *testing.T, svc *vm.Service, name string, want vm.State) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		v, err := svc.Get(context.Background(), name)
		if err == nil && v.State == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("vm %s state = %q (err %v), want %q", name, v.State, err, want)
		}
		time.Sleep(250 * time.Millisecond)
	}
}
