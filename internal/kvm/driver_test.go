package kvm

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"

	golibvirt "github.com/digitalocean/go-libvirt"

	"github.com/Satyam1023/kvmctl/internal/vm"
)

// fakeClient implements just enough of libvirt for the driver's create/delete/ownership paths.
// Calling a method it doesn't override panics (nil embedded interface), which keeps tests honest
// about what the driver touches.
type fakeClient struct {
	client

	domains map[string]string // name -> metadata ("" = not ours)
	vols    map[string]bool
	calls   []string

	failDefine error
	failStart  error
}

func newFakeClient() *fakeClient {
	return &fakeClient{
		domains: map[string]string{},
		vols:    map[string]bool{"base.qcow2": true},
	}
}

func (f *fakeClient) log(s string) { f.calls = append(f.calls, s) }

func (f *fakeClient) StoragePoolLookupByName(name string) (golibvirt.StoragePool, error) {
	return golibvirt.StoragePool{Name: name}, nil
}

func (f *fakeClient) StorageVolLookupByName(_ golibvirt.StoragePool, name string) (golibvirt.StorageVol, error) {
	if !f.vols[name] {
		return golibvirt.StorageVol{}, golibvirt.Error{Code: uint32(golibvirt.ErrNoStorageVol), Message: "no vol"}
	}
	return golibvirt.StorageVol{Name: name}, nil
}

func (f *fakeClient) StorageVolGetXMLDesc(v golibvirt.StorageVol, _ uint32) (string, error) {
	return `<volume><name>` + v.Name + `</name><capacity unit='bytes'>2147483648</capacity>` +
		`<target><path>/pool/` + v.Name + `</path><format type='qcow2'/></target></volume>`, nil
}

func (f *fakeClient) StorageVolCreateXML(_ golibvirt.StoragePool, x string, _ golibvirt.StorageVolCreateFlags) (golibvirt.StorageVol, error) {
	var v volumeXML
	if err := xmlUnmarshal(x, &v); err != nil {
		return golibvirt.StorageVol{}, err
	}
	if f.vols[v.Name] {
		return golibvirt.StorageVol{}, golibvirt.Error{Code: uint32(golibvirt.ErrStorageVolExist), Message: "exists"}
	}
	f.vols[v.Name] = true
	f.log("createvol " + v.Name)
	return golibvirt.StorageVol{Name: v.Name}, nil
}

func (f *fakeClient) StorageVolUpload(v golibvirt.StorageVol, r io.Reader, _, n uint64, _ golibvirt.StorageVolUploadFlags) error {
	b, _ := io.ReadAll(r)
	if uint64(len(b)) != n {
		return errors.New("short upload")
	}
	f.log("upload " + v.Name)
	return nil
}

func (f *fakeClient) StorageVolGetPath(v golibvirt.StorageVol) (string, error) {
	return "/pool/" + v.Name, nil
}

func (f *fakeClient) StorageVolDelete(v golibvirt.StorageVol, _ golibvirt.StorageVolDeleteFlags) error {
	delete(f.vols, v.Name)
	f.log("deletevol " + v.Name)
	return nil
}

func (f *fakeClient) DomainLookupByName(name string) (golibvirt.Domain, error) {
	if _, ok := f.domains[name]; !ok {
		return golibvirt.Domain{}, golibvirt.Error{Code: uint32(golibvirt.ErrNoDomain), Message: "no domain"}
	}
	return golibvirt.Domain{Name: name}, nil
}

func (f *fakeClient) DomainDefineXML(x string) (golibvirt.Domain, error) {
	if f.failDefine != nil {
		return golibvirt.Domain{}, f.failDefine
	}
	var d struct {
		Name string `xml:"name"`
		Meta struct {
			Inner string `xml:",innerxml"`
		} `xml:"metadata"`
	}
	if err := xmlUnmarshal(x, &d); err != nil {
		return golibvirt.Domain{}, err
	}
	f.domains[d.Name] = d.Meta.Inner
	f.log("define " + d.Name)
	return golibvirt.Domain{Name: d.Name}, nil
}

func (f *fakeClient) DomainUndefineFlags(d golibvirt.Domain, _ golibvirt.DomainUndefineFlagsValues) error {
	delete(f.domains, d.Name)
	f.log("undefine " + d.Name)
	return nil
}

func (f *fakeClient) DomainCreate(d golibvirt.Domain) error {
	if f.failStart != nil {
		return f.failStart
	}
	f.log("start " + d.Name)
	return nil
}

func (f *fakeClient) DomainDestroy(d golibvirt.Domain) error {
	f.log("destroy " + d.Name)
	return nil
}

func (f *fakeClient) DomainGetMetadata(d golibvirt.Domain, _ int32, _ golibvirt.OptString, _ golibvirt.DomainModificationImpact) (string, error) {
	m := f.domains[d.Name]
	if m == "" {
		return "", golibvirt.Error{Code: uint32(golibvirt.ErrNoDomainMetadata), Message: "no metadata"}
	}
	return m, nil
}

func (f *fakeClient) DomainGetInfo(golibvirt.Domain) (uint8, uint64, uint64, uint16, uint64, error) {
	return uint8(golibvirt.DomainShutoff), 1 << 20, 1 << 20, 1, 0, nil
}

func (f *fakeClient) ConnectListAllDomains(int32, golibvirt.ConnectListAllDomainsFlags) ([]golibvirt.Domain, uint32, error) {
	var out []golibvirt.Domain
	for name := range f.domains {
		out = append(out, golibvirt.Domain{Name: name})
	}
	return out, uint32(len(out)), nil
}

func newTestDriver(f *fakeClient) *Driver {
	return New(f, Config{Pool: "default", Network: "default"})
}

func start(b bool) *bool { return &b }

func TestCreateWithImageMakesDiskSeedAndDomain(t *testing.T) {
	f := newFakeClient()
	d := newTestDriver(f)
	_, err := d.Create(context.Background(), vm.Spec{Name: "web-1", VCPUs: 1, MemoryMiB: 512,
		DiskGiB: 10, Image: "base.qcow2", Start: start(true)})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	want := []string{"createvol web-1-disk.qcow2", "createvol web-1-seed.iso", "upload web-1-seed.iso", "define web-1", "start web-1"}
	if !slices.Equal(f.calls, want) {
		t.Errorf("calls =\n %v\nwant\n %v", f.calls, want)
	}
}

func TestCreateRollsBackWhenDefineFails(t *testing.T) {
	f := newFakeClient()
	f.failDefine = errors.New("boom")
	d := newTestDriver(f)
	_, err := d.Create(context.Background(), vm.Spec{Name: "web-1", VCPUs: 1, MemoryMiB: 512,
		DiskGiB: 10, Image: "base.qcow2", Start: start(true)})
	if err == nil {
		t.Fatal("expected error")
	}
	if f.vols["web-1-disk.qcow2"] || f.vols["web-1-seed.iso"] {
		t.Errorf("volumes left behind: %v", f.vols)
	}
	if !f.vols["base.qcow2"] {
		t.Error("rollback deleted the base image")
	}
}

func TestCreateRollsBackWhenStartFails(t *testing.T) {
	f := newFakeClient()
	f.failStart = errors.New("not enough memory")
	d := newTestDriver(f)
	_, err := d.Create(context.Background(), vm.Spec{Name: "web-1", VCPUs: 1, MemoryMiB: 512,
		DiskGiB: 10, Start: start(true)})
	if err == nil {
		t.Fatal("expected error")
	}
	if _, ok := f.domains["web-1"]; ok {
		t.Error("domain still defined after failed start")
	}
	if f.vols["web-1-disk.qcow2"] {
		t.Error("disk left behind after failed start")
	}
}

func TestCreateDoesNotDeleteVolumesItDidNotCreate(t *testing.T) {
	f := newFakeClient()
	f.vols["web-1-disk.qcow2"] = true // left over, or created by a racing request
	d := newTestDriver(f)
	_, err := d.Create(context.Background(), vm.Spec{Name: "web-1", VCPUs: 1, MemoryMiB: 512,
		DiskGiB: 10, Start: start(false)})
	if !errors.Is(err, vm.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if !f.vols["web-1-disk.qcow2"] {
		t.Error("rollback deleted a volume this request did not create")
	}
}

func TestCreateRejectsUnknownImageAndTooSmallDisk(t *testing.T) {
	f := newFakeClient()
	d := newTestDriver(f)
	ctx := context.Background()
	_, err := d.Create(ctx, vm.Spec{Name: "a", VCPUs: 1, MemoryMiB: 512, DiskGiB: 10, Image: "missing.qcow2", Start: start(false)})
	if !errors.Is(err, vm.ErrInvalid) {
		t.Errorf("missing image: err = %v, want ErrInvalid", err)
	}
	// base.qcow2 is 2 GiB in the fake.
	_, err = d.Create(ctx, vm.Spec{Name: "b", VCPUs: 1, MemoryMiB: 512, DiskGiB: 1, Image: "base.qcow2", Start: start(false)})
	if !errors.Is(err, vm.ErrInvalid) {
		t.Errorf("disk smaller than image: err = %v, want ErrInvalid", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("resources created for invalid requests: %v", f.calls)
	}
}

func TestForeignDomainsAreInvisible(t *testing.T) {
	f := newFakeClient()
	f.domains["win2k22"] = "" // exists, no kvmctl metadata
	d := newTestDriver(f)
	ctx := context.Background()

	if _, err := d.Get(ctx, "win2k22"); !errors.Is(err, vm.ErrNotFound) {
		t.Errorf("Get foreign: err = %v, want ErrNotFound", err)
	}
	if err := d.Delete(ctx, "win2k22"); !errors.Is(err, vm.ErrNotFound) {
		t.Errorf("Delete foreign: err = %v, want ErrNotFound", err)
	}
	if _, ok := f.domains["win2k22"]; !ok {
		t.Fatal("foreign domain was removed")
	}
	if exists, _ := d.Exists(ctx, "win2k22"); !exists {
		t.Error("Exists must report foreign domains so Create won't collide")
	}

	if _, err := d.Create(ctx, vm.Spec{Name: "mine", VCPUs: 1, MemoryMiB: 512, DiskGiB: 1, Start: start(false)}); err != nil {
		t.Fatal(err)
	}
	list, err := d.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Name != "mine" {
		t.Errorf("List = %+v, want only [mine]", list)
	}
}

func TestDeleteRemovesDomainAndItsVolumes(t *testing.T) {
	f := newFakeClient()
	d := newTestDriver(f)
	ctx := context.Background()
	if _, err := d.Create(ctx, vm.Spec{Name: "web-1", VCPUs: 1, MemoryMiB: 512, DiskGiB: 10,
		Image: "base.qcow2", Start: start(false)}); err != nil {
		t.Fatal(err)
	}
	if err := d.Delete(ctx, "web-1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.domains["web-1"]; ok {
		t.Error("domain still defined")
	}
	if f.vols["web-1-disk.qcow2"] || f.vols["web-1-seed.iso"] {
		t.Errorf("volumes left: %v", f.vols)
	}
	if !f.vols["base.qcow2"] {
		t.Error("base image deleted")
	}
}
