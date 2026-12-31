# kvmctl

A small REST API in Go for managing **KVM virtual machines** on a Linux host through **libvirt**.
You can create a VM from a cloud image (with your SSH key injected by cloud-init), start, stop,
reboot, snapshot, revert and delete it, and see its IP address, all over HTTP.

```bash
curl -s -X POST localhost:8080/v1/vms -H "Authorization: Bearer $TOKEN" -d '{
  "name": "web-1", "vcpus": 2, "memory_mib": 2048, "disk_gib": 20,
  "image": "debian-12-genericcloud-amd64.qcow2",
  "ssh_keys": ["'"$(cat ~/.ssh/id_ed25519.pub)"'"]
}'
# ...10-30 seconds later
curl -s localhost:8080/v1/vms/web-1 -H "Authorization: Bearer $TOKEN" | jq .ip_addresses
ssh debian@192.168.122.76
```

📺 **[See a full demo run](docs/demo.md)**: create a Debian VM, SSH in, snapshot, break something,
revert, delete. Produced by [`scripts/demo.sh`](scripts/demo.sh) against a real libvirtd.

**Highlights**

- **Pure Go, no cgo.** It talks to libvirtd over its RPC protocol on the unix socket, using
  [`digitalocean/go-libvirt`](https://github.com/digitalocean/go-libvirt). Static binary, distroless image.
- **Thin qcow2 overlays** on a shared base image: creating a VM takes about a second and uses
  almost no disk.
- **Cloud-init NoCloud seed ISO built in memory** (ISO 9660 + Rock Ridge) and uploaded through
  libvirt's storage API, so kvmctl never needs write access to the image directory.
- **All-or-nothing create.** Each step registers an undo, and any failure rolls back exactly what
  that request created.
- **Safe on a shared host.** kvmctl tags the VMs it creates (domain metadata in its own XML
  namespace) and can't see or touch anything else.
- **Secure defaults.** It refuses to listen on a non-loopback address without a bearer token,
  compares tokens in constant time, caps request size, rejects unknown JSON fields, and never
  leaks internal errors to clients.
- **Tested at three levels.** Unit tests for the rules and HTTP contract, a fake libvirt client
  for rollback paths, and integration tests that drive a real libvirtd through the whole lifecycle.

## Architecture

```mermaid
flowchart LR
    C[curl / client] -->|HTTP JSON + bearer token| A[api<br/>routing, auth, errors]
    A --> S[vm.Service<br/>validation, state rules,<br/>per-VM locks]
    S -->|Hypervisor interface| K[kvm.Driver<br/>domain/volume XML,<br/>rollback]
    K -->|libvirt RPC over<br/>unix socket| L[(libvirtd)]
    K --> CI[cloudinit<br/>NoCloud seed ISO]
    L --> Q[QEMU/KVM guests]
```

The service layer knows nothing about libvirt or HTTP; it depends on a small `Hypervisor`
interface. That keeps the business rules testable with an in-memory fake, and leaves room for
another backend later (Firecracker, a remote host).

Design decisions, the API contract, validation rules and the roadmap are in
**[docs/DESIGN.md](docs/DESIGN.md)**.

## API

| Method & path | Result |
|---|---|
| `GET /healthz` | 200 if libvirtd answers (no auth) |
| `GET /v1/vms` | list VMs |
| `POST /v1/vms` | create → 201 |
| `GET /v1/vms/{name}` | one VM, with IP addresses |
| `DELETE /v1/vms/{name}` | delete VM and its volumes → 204 |
| `POST /v1/vms/{name}/start` | power on |
| `POST /v1/vms/{name}/stop` | ACPI shutdown → 202; `?force=true` → power off |
| `POST /v1/vms/{name}/reboot` | ACPI reboot → 202 |
| `GET /v1/vms/{name}/snapshots` | list snapshots |
| `POST /v1/vms/{name}/snapshots` | `{"name": "before-upgrade"}` → 201 |
| `POST /v1/vms/{name}/snapshots/{snap}/revert` | revert |
| `DELETE /v1/vms/{name}/snapshots/{snap}` | delete snapshot → 204 |

Errors are always `{"error": {"code": "...", "message": "..."}}`, with codes `invalid_argument`
(400), `unauthenticated` (401), `not_found` (404), `already_exists` / `failed_precondition` (409),
`too_large` (413) and `internal` (500).

## Quick start

Requirements: Linux with KVM, libvirt (`libvirt-daemon-system`, `qemu-system-x86`), your user in
the `libvirt` group, and Go 1.24+.

```bash
# 1. Put a cloud image into the default storage pool (one time)
wget https://cloud.debian.org/images/cloud/bookworm/latest/debian-12-genericcloud-amd64.qcow2
virsh -c qemu:///system vol-create-as default debian-12-genericcloud-amd64.qcow2 3G --format qcow2
virsh -c qemu:///system vol-upload --pool default debian-12-genericcloud-amd64.qcow2 debian-12-genericcloud-amd64.qcow2

# 2. Run kvmctl
make build
export TOKEN=$(openssl rand -hex 16)
KVMCTL_TOKEN=$TOKEN ./bin/kvmctl            # listens on 127.0.0.1:8080
```

Configuration (flag / env):

| Flag | Env | Default |
|---|---|---|
| `-listen` | `KVMCTL_LISTEN` | `127.0.0.1:8080` |
| `-libvirt-socket` | `KVMCTL_LIBVIRT_SOCKET` | `/var/run/libvirt/libvirt-sock` |
| `-pool` | `KVMCTL_POOL` | `default` |
| `-network` | `KVMCTL_NETWORK` | `default` |
| n/a | `KVMCTL_TOKEN` | required unless listening on loopback |

### Docker

```bash
docker build -t kvmctl .
docker run --rm -p 8080:8080 -e KVMCTL_TOKEN=$TOKEN \
  -v /var/run/libvirt/libvirt-sock:/var/run/libvirt/libvirt-sock \
  --group-add $(getent group libvirt | cut -d: -f3) kvmctl
```

## Development

```bash
make test               # unit tests with the race detector, no libvirt needed
make test-integration   # real libvirtd; creates and removes kvmctl-it-* resources only
KVMCTL_TOKEN=$TOKEN SSH_KEY=~/.ssh/kvmctl_demo ./scripts/demo.sh   # end-to-end demo
make lint               # go vet + staticcheck
```

```
cmd/kvmctl/          entry point: flags, logging, graceful shutdown
internal/api/        HTTP handlers and middleware
internal/vm/         domain model, validation, state rules, Hypervisor interface
internal/vm/vmtest/  in-memory Hypervisor for tests
internal/kvm/        libvirt driver, XML builders, integration tests
internal/cloudinit/  NoCloud seed ISO builder
docs/DESIGN.md       design doc
```

### Two bugs that only real hardware caught

The first version referred to disks as libvirt *volumes* (`<disk type='volume'>`). Unit tests
passed, but on a real Debian host the VM failed to start: QEMU got `Permission denied` opening the
base image. The kernel audit log showed an AppArmor denial. `virt-aa-helper`, which writes each
VM's AppArmor profile, follows the qcow2 backing chain only for `type='file'` disks, so the base
image was never allowed. kvmctl now resolves volume paths and defines file disks.

The end-to-end demo found the second one. VMs booted but never got an IP. The serial console
showed a login prompt with the hostname still `localhost` and no cloud-init output at all, and
the kernel log had no AHCI or `sr0` lines. Debian's genericcloud kernel ships without the SATA
driver, so the guest never saw the seed CD-ROM and cloud-init disabled itself. The seed is now a
read-only virtio disk, and a unit test pins that down.

## Roadmap

Image import from a URL with checksum verification, Prometheus metrics, a libvirt event stream
exposed as server-sent events, a gRPC API next to REST, and multi-host placement over remote
libvirt. Details in [docs/DESIGN.md](docs/DESIGN.md#roadmap).

## License

MIT
