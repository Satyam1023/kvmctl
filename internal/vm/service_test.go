package vm_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/Satyam1023/kvmctl/internal/vm"
	"github.com/Satyam1023/kvmctl/internal/vm/vmtest"
)

func newService(t *testing.T) (*vm.Service, *vmtest.Fake) {
	t.Helper()
	f := vmtest.New()
	return vm.NewService(f), f
}

func boolp(b bool) *bool { return &b }

func TestCreateAppliesDefaults(t *testing.T) {
	svc, _ := newService(t)
	got, err := svc.Create(context.Background(), vm.Spec{Name: "web-1"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got.VCPUs != 1 || got.MemoryMiB != 1024 || got.DiskGiB != 10 {
		t.Errorf("defaults not applied: %+v", got)
	}
	if got.State != vm.StateRunning {
		t.Errorf("start defaults to true, got state %q", got.State)
	}
}

func TestCreateCanSkipStart(t *testing.T) {
	svc, _ := newService(t)
	got, err := svc.Create(context.Background(), vm.Spec{Name: "web-1", Start: boolp(false)})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != vm.StateStopped {
		t.Errorf("state = %q, want stopped", got.State)
	}
}

func TestCreateValidation(t *testing.T) {
	cases := map[string]vm.Spec{
		"empty name":        {Name: ""},
		"uppercase name":    {Name: "Web"},
		"leading digit":     {Name: "1web"},
		"trailing hyphen":   {Name: "web-"},
		"underscore":        {Name: "web_1"},
		"too long name":     {Name: "a" + strings.Repeat("b", 63)},
		"too many vcpus":    {Name: "ok", VCPUs: 33},
		"negative vcpus":    {Name: "ok", VCPUs: -1},
		"too little memory": {Name: "ok", MemoryMiB: 64},
		"too much memory":   {Name: "ok", MemoryMiB: 70000},
		"disk too big":      {Name: "ok", DiskGiB: 2000},
		"image path escape": {Name: "ok", Image: "../etc/passwd"},
		"image with slash":  {Name: "ok", Image: "a/b.qcow2"},
		"bad ssh key":       {Name: "ok", SSHKeys: []string{"not-a-key"}},
		"ssh key with \\n":  {Name: "ok", SSHKeys: []string{"ssh-ed25519 AAAA\nruncmd"}},
	}
	for name, spec := range cases {
		t.Run(name, func(t *testing.T) {
			svc, f := newService(t)
			_, err := svc.Create(context.Background(), spec)
			if !errors.Is(err, vm.ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
			if len(f.Calls) != 0 {
				t.Errorf("hypervisor was called: %v", f.Calls)
			}
		})
	}
}

func TestCreateAcceptsValidInput(t *testing.T) {
	svc, _ := newService(t)
	_, err := svc.Create(context.Background(), vm.Spec{
		Name: "db-primary-2", VCPUs: 4, MemoryMiB: 4096, DiskGiB: 40,
		Image:   "debian-12-genericcloud-amd64.qcow2",
		SSHKeys: []string{"ssh-ed25519 AAAAC3Nz user@host", "ecdsa-sha2-nistp256 AAAA x"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
}

func TestCreateRefusesNameTakenByForeignDomain(t *testing.T) {
	svc, f := newService(t)
	f.Foreign["win2k22"] = true
	_, err := svc.Create(context.Background(), vm.Spec{Name: "win2k22"})
	if !errors.Is(err, vm.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if len(f.Calls) != 0 {
		t.Errorf("hypervisor Create was called: %v", f.Calls)
	}
}

func TestCreateRefusesDuplicate(t *testing.T) {
	svc, _ := newService(t)
	ctx := context.Background()
	if _, err := svc.Create(ctx, vm.Spec{Name: "web-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(ctx, vm.Spec{Name: "web-1"}); !errors.Is(err, vm.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
}

func TestConcurrentCreatesOfSameNameOnlyOneWins(t *testing.T) {
	svc, f := newService(t)
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := svc.Create(context.Background(), vm.Spec{Name: "race"})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	ok := 0
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, vm.ErrConflict):
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 {
		t.Errorf("%d creates succeeded, want exactly 1 (calls: %v)", ok, f.Calls)
	}
}

func TestStateRules(t *testing.T) {
	type action func(*vm.Service, context.Context) error
	start := func(s *vm.Service, ctx context.Context) error { _, err := s.Start(ctx, "v"); return err }
	stop := func(s *vm.Service, ctx context.Context) error { return s.Stop(ctx, "v", false) }
	kill := func(s *vm.Service, ctx context.Context) error { return s.Stop(ctx, "v", true) }
	reboot := func(s *vm.Service, ctx context.Context) error { return s.Reboot(ctx, "v") }

	cases := []struct {
		name   string
		from   vm.State
		act    action
		wantOK bool
	}{
		{"start stopped", vm.StateStopped, start, true},
		{"start crashed", vm.StateCrashed, start, true},
		{"start running", vm.StateRunning, start, false},
		{"stop running", vm.StateRunning, stop, true},
		{"stop stopped", vm.StateStopped, stop, false},
		{"force stop paused", vm.StatePaused, kill, true},
		{"force stop stopping", vm.StateStopping, kill, true},
		{"force stop stopped", vm.StateStopped, kill, false},
		{"reboot running", vm.StateRunning, reboot, true},
		{"reboot stopped", vm.StateStopped, reboot, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, f := newService(t)
			f.Put(vm.VM{Name: "v", State: tc.from})
			err := tc.act(svc, context.Background())
			if tc.wantOK && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.wantOK && !errors.Is(err, vm.ErrInvalidState) {
				t.Fatalf("err = %v, want ErrInvalidState", err)
			}
		})
	}
}

func TestForceStopUsesPowerOff(t *testing.T) {
	svc, f := newService(t)
	f.Put(vm.VM{Name: "v", State: vm.StateRunning})
	if err := svc.Stop(context.Background(), "v", true); err != nil {
		t.Fatal(err)
	}
	if got := f.Calls; len(got) != 1 || got[0] != "PowerOff v" {
		t.Errorf("calls = %v, want [PowerOff v]", got)
	}
}

func TestActionsOnMissingVMReturnNotFound(t *testing.T) {
	svc, f := newService(t)
	f.Foreign["win2k22"] = true // exists, but not ours: must look missing
	ctx := context.Background()
	for _, name := range []string{"nope", "win2k22"} {
		checks := map[string]error{
			"get":    func() error { _, err := svc.Get(ctx, name); return err }(),
			"start":  func() error { _, err := svc.Start(ctx, name); return err }(),
			"stop":   svc.Stop(ctx, name, false),
			"delete": svc.Delete(ctx, name),
			"snap":   func() error { _, err := svc.CreateSnapshot(ctx, name, "s1", ""); return err }(),
		}
		for action, err := range checks {
			if !errors.Is(err, vm.ErrNotFound) {
				t.Errorf("%s %s: err = %v, want ErrNotFound", action, name, err)
			}
		}
	}
}

func TestSnapshotNameValidation(t *testing.T) {
	svc, f := newService(t)
	f.Put(vm.VM{Name: "v", State: vm.StateRunning})
	ctx := context.Background()
	for _, bad := range []string{"", "-x", "a/b", "has space", strings.Repeat("a", 65)} {
		if _, err := svc.CreateSnapshot(ctx, "v", bad, ""); !errors.Is(err, vm.ErrInvalid) {
			t.Errorf("snapshot %q: err = %v, want ErrInvalid", bad, err)
		}
		if err := svc.RevertSnapshot(ctx, "v", bad); !errors.Is(err, vm.ErrInvalid) {
			t.Errorf("revert %q: err = %v, want ErrInvalid", bad, err)
		}
	}
	if _, err := svc.CreateSnapshot(ctx, "v", "before-upgrade.1", "pre apt upgrade"); err != nil {
		t.Errorf("valid snapshot: %v", err)
	}
}

func TestSnapshotLifecycle(t *testing.T) {
	svc, f := newService(t)
	f.Put(vm.VM{Name: "v", State: vm.StateRunning})
	ctx := context.Background()
	if _, err := svc.CreateSnapshot(ctx, "v", "s1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateSnapshot(ctx, "v", "s1", ""); !errors.Is(err, vm.ErrConflict) {
		t.Errorf("duplicate snapshot: err = %v, want ErrConflict", err)
	}
	f.SetState("v", vm.StateStopped)
	if err := svc.RevertSnapshot(ctx, "v", "s1"); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.Get(ctx, "v")
	if got.State != vm.StateRunning {
		t.Errorf("after revert state = %q, want running", got.State)
	}
	if err := svc.DeleteSnapshot(ctx, "v", "s1"); err != nil {
		t.Fatal(err)
	}
	snaps, _ := svc.ListSnapshots(ctx, "v")
	if len(snaps) != 0 {
		t.Errorf("snapshots left: %v", snaps)
	}
}
