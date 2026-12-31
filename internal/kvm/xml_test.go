package kvm

import (
	"encoding/xml"
	"strings"
	"testing"
)

func TestDomainXML(t *testing.T) {
	out, err := buildDomainXML(domainParams{
		Name: "web-1", VCPUs: 2, MemoryMiB: 2048, Network: "default",
		DiskPath: "/pool/web-1-disk.qcow2", SeedPath: "/pool/web-1-seed.iso",
		Meta: instanceMeta{Image: "debian.qcow2", DiskGiB: 20, CreatedAt: "2026-01-01T00:00:00Z",
			Volumes: []string{"web-1-disk.qcow2", "web-1-seed.iso"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Round-trip into a loose struct to check what libvirt will see.
	var d struct {
		Type   string `xml:"type,attr"`
		Name   string `xml:"name"`
		Memory struct {
			Unit  string `xml:"unit,attr"`
			Value int    `xml:",chardata"`
		} `xml:"memory"`
		VCPU  int `xml:"vcpu"`
		Disks []struct {
			Type   string `xml:"type,attr"`
			Device string `xml:"device,attr"`
			Source struct {
				File string `xml:"file,attr"`
			} `xml:"source"`
			Target struct {
				Dev string `xml:"dev,attr"`
				Bus string `xml:"bus,attr"`
			} `xml:"target"`
			ReadOnly *struct{} `xml:"readonly"`
		} `xml:"devices>disk"`
		Net struct {
			Source struct {
				Network string `xml:"network,attr"`
			} `xml:"source"`
		} `xml:"devices>interface"`
	}
	if err := xml.Unmarshal([]byte(out), &d); err != nil {
		t.Fatalf("generated XML does not parse: %v\n%s", err, out)
	}
	if d.Type != "kvm" || d.Name != "web-1" || d.VCPU != 2 || d.Memory.Value != 2048 || d.Memory.Unit != "MiB" {
		t.Errorf("basic fields wrong: %+v", d)
	}
	if len(d.Disks) != 2 {
		t.Fatalf("want disk + seed, got %d disks", len(d.Disks))
	}
	if disk := d.Disks[0]; disk.Type != "file" || disk.Device != "disk" || disk.Source.File != "/pool/web-1-disk.qcow2" ||
		disk.Target.Dev != "vda" || disk.Target.Bus != "virtio" || disk.ReadOnly != nil {
		t.Errorf("main disk wrong: %+v", disk)
	}
	// The seed must be on virtio: minimal cloud kernels (Debian genericcloud) have no AHCI
	// driver, so a SATA CD-ROM is invisible to the guest and cloud-init never runs.
	if seed := d.Disks[1]; seed.Device != "disk" || seed.Source.File != "/pool/web-1-seed.iso" ||
		seed.Target.Bus != "virtio" || seed.Target.Dev != "vdb" || seed.ReadOnly == nil {
		t.Errorf("seed disk wrong: %+v", seed)
	}
	if d.Net.Source.Network != "default" {
		t.Errorf("network = %q", d.Net.Source.Network)
	}

	// The metadata element must be namespaced or libvirt rejects it.
	if !strings.Contains(out, `<kvmctl:instance xmlns:kvmctl="`+metadataNS+`">`) {
		t.Errorf("metadata not namespaced:\n%s", out)
	}
}

func TestDomainXMLWithoutSeed(t *testing.T) {
	out, err := buildDomainXML(domainParams{Name: "blank", VCPUs: 1, MemoryMiB: 512,
		Network: "default", DiskPath: "/pool/blank-disk.qcow2"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "vdb") {
		t.Errorf("unexpected seed disk without seed:\n%s", out)
	}
}

func TestDomainXMLEscapesValues(t *testing.T) {
	out, err := buildDomainXML(domainParams{Name: "x", VCPUs: 1, MemoryMiB: 512,
		Network: "default", DiskPath: "/pool/x-disk.qcow2",
		Meta: instanceMeta{Image: `evil"><devices/>&`}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, `evil"><devices/>`) {
		t.Errorf("value not escaped:\n%s", out)
	}
}

func TestMetadataRoundTrip(t *testing.T) {
	in := instanceMeta{Image: "deb.qcow2", DiskGiB: 20, CreatedAt: "2026-01-01T00:00:00Z",
		Volumes: []string{"a", "b"}}
	s, _ := in.marshal()
	// libvirt hands it back with its own prefix; parsing must not care.
	s = strings.Replace(s, "<instance>", `<k:instance xmlns:k="`+metadataNS+`">`, 1)
	s = strings.Replace(s, "</instance>", "</k:instance>", 1)
	out, err := parseMeta(s)
	if err != nil {
		t.Fatal(err)
	}
	if out.Image != in.Image || out.DiskGiB != 20 || len(out.Volumes) != 2 || out.createdAt().Year() != 2026 {
		t.Errorf("round trip = %+v", out)
	}
}

func TestDiskVolumeXMLWithBackingStore(t *testing.T) {
	out, err := buildDiskVolumeXML("web-1-disk.qcow2", 20<<30,
		&baseImage{Path: "/var/lib/libvirt/images/debian.qcow2", Format: "qcow2"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"<name>web-1-disk.qcow2</name>",
		`<capacity unit="bytes">21474836480</capacity>`,
		`<format type="qcow2"></format>`,
		"<path>/var/lib/libvirt/images/debian.qcow2</path>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in\n%s", want, out)
		}
	}
	blank, _ := buildDiskVolumeXML("b", 1<<30, nil)
	if strings.Contains(blank, "backingStore") {
		t.Errorf("blank disk has a backing store:\n%s", blank)
	}
}

func TestParseVolumeXML(t *testing.T) {
	got, err := parseVolumeXML(`<volume type='file'>
  <name>debian.qcow2</name>
  <capacity unit='bytes'>3221225472</capacity>
  <target><path>/var/lib/libvirt/images/debian.qcow2</path><format type='qcow2'/></target>
</volume>`)
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != "/var/lib/libvirt/images/debian.qcow2" || got.Format != "qcow2" || got.CapacityBytes != 3<<30 {
		t.Errorf("got %+v", got)
	}
}

func TestSnapshotXML(t *testing.T) {
	out, _ := buildSnapshotXML("s1", "before upgrade", true)
	for _, want := range []string{"<name>s1</name>", `<disk name="vda" snapshot="internal">`, `<disk name="vdb" snapshot="no">`} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in\n%s", want, out)
		}
	}
	si, created, err := parseSnapshotXML(`<domainsnapshot><name>s1</name><state>running</state><creationTime>1767225600</creationTime></domainsnapshot>`)
	if err != nil || si.Name != "s1" || si.State != "running" || created.Year() != 2026 {
		t.Errorf("parse: %+v %v %v", si, created, err)
	}
}
