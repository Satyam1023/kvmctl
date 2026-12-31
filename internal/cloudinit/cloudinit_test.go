package cloudinit_test

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	diskfs "github.com/diskfs/go-diskfs"

	"github.com/Satyam1023/kvmctl/internal/cloudinit"
)

// readISO opens the image with go-diskfs and returns the files in its root directory.
func readISO(t *testing.T, img []byte) (label string, files map[string]string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "seed.iso")
	if err := os.WriteFile(path, img, 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := diskfs.Open(path, diskfs.WithOpenMode(diskfs.ReadOnly))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer d.Close()
	fs, err := d.GetFilesystem(0)
	if err != nil {
		t.Fatalf("not a readable ISO: %v", err)
	}
	entries, err := fs.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	files = map[string]string{}
	for _, e := range entries {
		f, err := fs.OpenFile(e.Name(), os.O_RDONLY)
		if err != nil {
			t.Fatalf("open %s: %v", e.Name(), err)
		}
		data, _ := io.ReadAll(f)
		files[e.Name()] = string(data)
	}
	// go-diskfs pads the label with NULs; blkid (what cloud-init uses) trims them.
	return strings.Trim(fs.Label(), " \x00"), files
}

func TestSeedISOHasNoCloudLayout(t *testing.T) {
	img, err := cloudinit.SeedISO(cloudinit.Config{
		InstanceID: "3f6c-uuid",
		Hostname:   "web-1",
		SSHKeys:    []string{"ssh-ed25519 AAAAC3Nza me@laptop"},
	})
	if err != nil {
		t.Fatalf("SeedISO: %v", err)
	}
	label, files := readISO(t, img)
	if !strings.EqualFold(label, "cidata") {
		t.Errorf("volume label = %q, want cidata (cloud-init NoCloud looks for it)", label)
	}
	// Exact names matter: cloud-init reads "meta-data" and "user-data", so the ISO must keep the
	// hyphen (Rock Ridge) instead of the 8.3 "META_DAT" form.
	for _, name := range []string{"meta-data", "user-data"} {
		if _, ok := files[name]; !ok {
			t.Fatalf("missing %q; files = %v", name, keys(files))
		}
	}
	if !strings.Contains(files["meta-data"], "instance-id: 3f6c-uuid") ||
		!strings.Contains(files["meta-data"], "local-hostname: web-1") {
		t.Errorf("meta-data = %q", files["meta-data"])
	}

	ud := files["user-data"]
	body, ok := strings.CutPrefix(ud, "#cloud-config\n")
	if !ok {
		t.Fatalf("user-data must start with #cloud-config, got %q", ud)
	}
	var cfg struct {
		Hostname string   `json:"hostname"`
		Keys     []string `json:"ssh_authorized_keys"`
	}
	if err := json.Unmarshal([]byte(body), &cfg); err != nil {
		t.Fatalf("user-data body is not JSON (JSON is valid YAML and cannot be injected into): %v", err)
	}
	if cfg.Hostname != "web-1" || len(cfg.Keys) != 1 || cfg.Keys[0] != "ssh-ed25519 AAAAC3Nza me@laptop" {
		t.Errorf("user-data = %+v", cfg)
	}
}

func TestSeedISORequiresInstanceIDAndHostname(t *testing.T) {
	if _, err := cloudinit.SeedISO(cloudinit.Config{Hostname: "x"}); err == nil {
		t.Error("expected error without instance id")
	}
	if _, err := cloudinit.SeedISO(cloudinit.Config{InstanceID: "x"}); err == nil {
		t.Error("expected error without hostname")
	}
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
