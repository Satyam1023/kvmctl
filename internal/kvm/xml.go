package kvm

import (
	"encoding/xml"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// metadataNS marks domains created by kvmctl. Only domains carrying an element in this namespace
// are visible through the API.
const metadataNS = "https://github.com/Satyam1023/kvmctl/v1"

// instanceMeta is stored inside the domain's <metadata>.
type instanceMeta struct {
	XMLName   xml.Name `xml:"instance"`
	Image     string   `xml:"image,omitempty"`
	DiskGiB   int      `xml:"disk_gib"`
	CreatedAt string   `xml:"created_at"`
	Volumes   []string `xml:"volumes>volume"`
}

func (m instanceMeta) marshal() (string, error) {
	b, err := xml.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// parseMeta reads the element returned by virDomainGetMetadata (namespace prefixes ignored).
func parseMeta(s string) (instanceMeta, error) {
	var m instanceMeta
	if err := xml.Unmarshal([]byte(s), &m); err != nil {
		return m, fmt.Errorf("parse kvmctl metadata: %w", err)
	}
	return m, nil
}

func (m instanceMeta) createdAt() time.Time {
	t, _ := time.Parse(time.RFC3339, m.CreatedAt)
	return t
}

// domainParams are the inputs for a domain definition.
type domainParams struct {
	Name      string
	VCPUs     int
	MemoryMiB int
	Network   string
	DiskPath  string
	SeedPath  string // empty: no cloud-init seed disk
	Meta      instanceMeta
}

type domainXML struct {
	XMLName  xml.Name `xml:"domain"`
	Type     string   `xml:"type,attr"`
	Name     string   `xml:"name"`
	Metadata struct {
		Inner string `xml:",innerxml"`
	} `xml:"metadata"`
	Memory struct {
		Unit  string `xml:"unit,attr"`
		Value int    `xml:",chardata"`
	} `xml:"memory"`
	VCPU int `xml:"vcpu"`
	OS   struct {
		Type struct {
			Arch    string `xml:"arch,attr"`
			Machine string `xml:"machine,attr"`
			Value   string `xml:",chardata"`
		} `xml:"type"`
		Boot []struct {
			Dev string `xml:"dev,attr"`
		} `xml:"boot"`
	} `xml:"os"`
	Features struct {
		ACPI struct{} `xml:"acpi"`
		APIC struct{} `xml:"apic"`
	} `xml:"features"`
	CPU struct {
		Mode string `xml:"mode,attr"`
	} `xml:"cpu"`
	Clock struct {
		Offset string `xml:"offset,attr"`
	} `xml:"clock"`
	OnPoweroff string     `xml:"on_poweroff"`
	OnReboot   string     `xml:"on_reboot"`
	OnCrash    string     `xml:"on_crash"`
	Devices    devicesXML `xml:"devices"`
}

type devicesXML struct {
	Disks      []diskXML `xml:"disk"`
	Interfaces []struct {
		Type   string `xml:"type,attr"`
		Source struct {
			Network string `xml:"network,attr"`
		} `xml:"source"`
		Model struct {
			Type string `xml:"type,attr"`
		} `xml:"model"`
	} `xml:"interface"`
	Serial struct {
		Type string `xml:"type,attr"`
	} `xml:"serial"`
	Console struct {
		Type string `xml:"type,attr"`
	} `xml:"console"`
	Channel struct {
		Type   string `xml:"type,attr"`
		Target struct {
			Type string `xml:"type,attr"`
			Name string `xml:"name,attr"`
		} `xml:"target"`
	} `xml:"channel"`
	RNG struct {
		Model   string `xml:"model,attr"`
		Backend struct {
			Model string `xml:"model,attr"`
			Value string `xml:",chardata"`
		} `xml:"backend"`
	} `xml:"rng"`
	MemBalloon struct {
		Model string `xml:"model,attr"`
	} `xml:"memballoon"`
}

type diskXML struct {
	Type   string `xml:"type,attr"`
	Device string `xml:"device,attr"`
	Driver struct {
		Name string `xml:"name,attr"`
		Type string `xml:"type,attr"`
	} `xml:"driver"`
	Source struct {
		File string `xml:"file,attr"`
	} `xml:"source"`
	Target struct {
		Dev string `xml:"dev,attr"`
		Bus string `xml:"bus,attr"`
	} `xml:"target"`
	ReadOnly *struct{} `xml:"readonly"`
}

// Device names, used again when snapshotting.
const (
	diskDev = "vda"
	seedDev = "vdb"
)

// buildDomainXML renders a q35 KVM guest with a virtio disk and NIC, a serial console, the QEMU
// guest agent channel and, if SeedPath is set, the cloud-init seed as a second, read-only virtio
// disk. Not a SATA CD-ROM: minimal cloud kernels (e.g. Debian genericcloud) ship without the AHCI
// driver, so the guest would never see it and cloud-init would disable itself.
//
// Disks are type='file' rather than type='volume': on AppArmor hosts virt-aa-helper only follows
// the qcow2 backing chain for file disks, so a volume disk can't read its base image.
func buildDomainXML(p domainParams) (string, error) {
	meta, err := p.Meta.marshal()
	if err != nil {
		return "", err
	}
	var d domainXML
	d.Type = "kvm"
	d.Name = p.Name
	// Give the element an explicit prefix bound to our namespace, as libvirt requires.
	d.Metadata.Inner = strings.Replace(meta, "<instance>",
		`<kvmctl:instance xmlns:kvmctl="`+metadataNS+`">`, 1)
	d.Metadata.Inner = strings.Replace(d.Metadata.Inner, "</instance>", "</kvmctl:instance>", 1)
	d.Memory.Unit = "MiB"
	d.Memory.Value = p.MemoryMiB
	d.VCPU = p.VCPUs
	d.OS.Type.Arch = "x86_64"
	d.OS.Type.Machine = "q35"
	d.OS.Type.Value = "hvm"
	d.OS.Boot = []struct {
		Dev string `xml:"dev,attr"`
	}{{Dev: "hd"}}
	d.CPU.Mode = "host-passthrough"
	d.Clock.Offset = "utc"
	d.OnPoweroff, d.OnReboot, d.OnCrash = "destroy", "restart", "destroy"

	disk := diskXML{Type: "file", Device: "disk"}
	disk.Driver.Name, disk.Driver.Type = "qemu", "qcow2"
	disk.Source.File = p.DiskPath
	disk.Target.Dev, disk.Target.Bus = diskDev, "virtio"
	d.Devices.Disks = append(d.Devices.Disks, disk)

	if p.SeedPath != "" {
		seed := diskXML{Type: "file", Device: "disk", ReadOnly: &struct{}{}}
		seed.Driver.Name, seed.Driver.Type = "qemu", "raw"
		seed.Source.File = p.SeedPath
		seed.Target.Dev, seed.Target.Bus = seedDev, "virtio"
		d.Devices.Disks = append(d.Devices.Disks, seed)
	}

	d.Devices.Interfaces = make([]struct {
		Type   string `xml:"type,attr"`
		Source struct {
			Network string `xml:"network,attr"`
		} `xml:"source"`
		Model struct {
			Type string `xml:"type,attr"`
		} `xml:"model"`
	}, 1)
	d.Devices.Interfaces[0].Type = "network"
	d.Devices.Interfaces[0].Source.Network = p.Network
	d.Devices.Interfaces[0].Model.Type = "virtio"
	d.Devices.Serial.Type = "pty"
	d.Devices.Console.Type = "pty"
	d.Devices.Channel.Type = "unix"
	d.Devices.Channel.Target.Type, d.Devices.Channel.Target.Name = "virtio", "org.qemu.guest_agent.0"
	d.Devices.RNG.Model = "virtio"
	d.Devices.RNG.Backend.Model, d.Devices.RNG.Backend.Value = "random", "/dev/urandom"
	d.Devices.MemBalloon.Model = "virtio"

	b, err := xml.MarshalIndent(d, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ---- storage volumes ----

type volumeXML struct {
	XMLName  xml.Name `xml:"volume"`
	Name     string   `xml:"name"`
	Capacity struct {
		Unit  string `xml:"unit,attr"`
		Value uint64 `xml:",chardata"`
	} `xml:"capacity"`
	Target struct {
		Path   string `xml:"path,omitempty"`
		Format struct {
			Type string `xml:"type,attr"`
		} `xml:"format"`
	} `xml:"target"`
	BackingStore *struct {
		Path   string `xml:"path"`
		Format struct {
			Type string `xml:"type,attr"`
		} `xml:"format"`
	} `xml:"backingStore,omitempty"`
}

// baseImage describes the backing volume a VM disk is layered on.
type baseImage struct {
	Path          string
	Format        string
	CapacityBytes uint64
}

// buildDiskVolumeXML returns a thin qcow2 volume of sizeBytes, layered on base if given.
func buildDiskVolumeXML(name string, sizeBytes uint64, base *baseImage) (string, error) {
	var v volumeXML
	v.Name = name
	v.Capacity.Unit, v.Capacity.Value = "bytes", sizeBytes
	v.Target.Format.Type = "qcow2"
	if base != nil {
		v.BackingStore = &struct {
			Path   string `xml:"path"`
			Format struct {
				Type string `xml:"type,attr"`
			} `xml:"format"`
		}{Path: base.Path}
		v.BackingStore.Format.Type = base.Format
	}
	b, err := xml.MarshalIndent(v, "", "  ")
	return string(b), err
}

// buildRawVolumeXML returns a raw volume of exactly sizeBytes (for the seed ISO).
func buildRawVolumeXML(name string, sizeBytes uint64) (string, error) {
	var v volumeXML
	v.Name = name
	v.Capacity.Unit, v.Capacity.Value = "bytes", sizeBytes
	v.Target.Format.Type = "raw"
	b, err := xml.MarshalIndent(v, "", "  ")
	return string(b), err
}

// parseVolumeXML reads path, format and capacity from virStorageVolGetXMLDesc output.
func parseVolumeXML(s string) (baseImage, error) {
	var v volumeXML
	if err := xml.Unmarshal([]byte(s), &v); err != nil {
		return baseImage{}, fmt.Errorf("parse volume XML: %w", err)
	}
	cap, err := toBytes(v.Capacity.Value, v.Capacity.Unit)
	if err != nil {
		return baseImage{}, err
	}
	format := v.Target.Format.Type
	if format == "" {
		format = "raw"
	}
	return baseImage{Path: v.Target.Path, Format: format, CapacityBytes: cap}, nil
}

func toBytes(n uint64, unit string) (uint64, error) {
	switch strings.ToLower(unit) {
	case "", "b", "bytes":
		return n, nil
	case "k", "kib":
		return n << 10, nil
	case "m", "mib":
		return n << 20, nil
	case "g", "gib":
		return n << 30, nil
	case "t", "tib":
		return n << 40, nil
	}
	return 0, fmt.Errorf("unknown capacity unit %q", unit)
}

// ---- snapshots ----

// buildSnapshotXML describes an internal snapshot. The read-only raw seed disk can't be
// snapshotted, so it is excluded explicitly.
func buildSnapshotXML(name, description string, hasSeed bool) (string, error) {
	type disk struct {
		Name     string `xml:"name,attr"`
		Snapshot string `xml:"snapshot,attr"`
	}
	s := struct {
		XMLName     xml.Name `xml:"domainsnapshot"`
		Name        string   `xml:"name"`
		Description string   `xml:"description,omitempty"`
		Disks       []disk   `xml:"disks>disk"`
	}{Name: name, Description: description}
	s.Disks = append(s.Disks, disk{Name: diskDev, Snapshot: "internal"})
	if hasSeed {
		s.Disks = append(s.Disks, disk{Name: seedDev, Snapshot: "no"})
	}
	b, err := xml.MarshalIndent(s, "", "  ")
	return string(b), err
}

type snapshotInfo struct {
	Name        string `xml:"name"`
	Description string `xml:"description"`
	State       string `xml:"state"`
	Created     string `xml:"creationTime"`
}

func parseSnapshotXML(s string) (snapshotInfo, time.Time, error) {
	var si snapshotInfo
	if err := xml.Unmarshal([]byte(s), &si); err != nil {
		return si, time.Time{}, fmt.Errorf("parse snapshot XML: %w", err)
	}
	var created time.Time
	if secs, err := strconv.ParseInt(strings.TrimSpace(si.Created), 10, 64); err == nil {
		created = time.Unix(secs, 0).UTC()
	}
	return si, created, nil
}
