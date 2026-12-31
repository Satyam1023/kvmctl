// Package cloudinit builds NoCloud seed images for cloud-init.
//
// A NoCloud seed is a small filesystem labelled "cidata" holding two files, meta-data and
// user-data. Attaching it to a VM as a read-only disk is enough for cloud images (Debian, Ubuntu, Fedora,
// ...) to set their hostname and SSH keys on first boot.
package cloudinit

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	diskfs "github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/disk"
	"github.com/diskfs/go-diskfs/filesystem"
	"github.com/diskfs/go-diskfs/filesystem/iso9660"
)

// Config is what goes into the seed.
type Config struct {
	InstanceID string
	Hostname   string
	SSHKeys    []string
}

// SeedISO returns an ISO 9660 image (with Rock Ridge, so the file names survive)
// containing the NoCloud meta-data and user-data for cfg.
func SeedISO(cfg Config) ([]byte, error) {
	if cfg.InstanceID == "" || cfg.Hostname == "" {
		return nil, errors.New("cloudinit: instance id and hostname are required")
	}
	userData, err := UserData(cfg)
	if err != nil {
		return nil, err
	}
	metaData := fmt.Sprintf("instance-id: %s\nlocal-hostname: %s\n", cfg.InstanceID, cfg.Hostname)

	dir, err := os.MkdirTemp("", "kvmctl-seed-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	work := filepath.Join(dir, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "seed.iso")
	d, err := diskfs.Create(path, 1<<20, diskfs.SectorSizeDefault)
	if err != nil {
		return nil, fmt.Errorf("cloudinit: create image: %w", err)
	}
	defer d.Close()
	d.LogicalBlocksize = 2048

	fs, err := d.CreateFilesystem(disk.FilesystemSpec{
		Partition:   0,
		FSType:      filesystem.TypeISO9660,
		VolumeLabel: "cidata",
		WorkDir:     work,
	})
	if err != nil {
		return nil, fmt.Errorf("cloudinit: create filesystem: %w", err)
	}
	for name, content := range map[string]string{"meta-data": metaData, "user-data": userData} {
		f, err := fs.OpenFile(name, os.O_CREATE|os.O_RDWR)
		if err != nil {
			return nil, fmt.Errorf("cloudinit: %s: %w", name, err)
		}
		if _, err := f.Write([]byte(content)); err != nil {
			return nil, fmt.Errorf("cloudinit: %s: %w", name, err)
		}
	}
	iso, ok := fs.(*iso9660.FileSystem)
	if !ok {
		return nil, errors.New("cloudinit: unexpected filesystem type")
	}
	if err := iso.Finalize(iso9660.FinalizeOptions{
		RockRidge: true, VolumeIdentifier: "cidata",
	}); err != nil {
		return nil, fmt.Errorf("cloudinit: finalize: %w", err)
	}
	return os.ReadFile(path)
}

// UserData renders the #cloud-config document. The body is JSON, which is valid YAML, so no
// value (an SSH key comment, a hostname) can break out of its field.
func UserData(cfg Config) (string, error) {
	keys := cfg.SSHKeys
	if keys == nil {
		keys = []string{}
	}
	body, err := json.MarshalIndent(map[string]any{
		"hostname":            cfg.Hostname,
		"preserve_hostname":   false,
		"ssh_authorized_keys": keys,
		"ssh_pwauth":          false,
	}, "", "  ")
	if err != nil {
		return "", err
	}
	return "#cloud-config\n" + string(body) + "\n", nil
}
