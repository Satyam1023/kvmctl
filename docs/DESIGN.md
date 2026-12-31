# kvmctl design

## Goal

A small, honest REST service for managing KVM virtual machines on one Linux host through libvirt.
You can create a VM from a cloud image, start, stop, reboot, snapshot, revert and delete it, and see
its IP address, all with `curl`.

Not in scope for v1: clustering/multi-host, live migration, custom networks, a web UI, image
download. They are listed under [Roadmap](#roadmap).

## Architecture

```mermaid
flowchart LR
    C[curl / client] -->|HTTP JSON + bearer token| A[internal/api<br/>routing, auth, errors]
    A --> S[internal/vm<br/>Service: validation,<br/>state rules, per-VM locks]
    S -->|Hypervisor interface| K[internal/kvm<br/>libvirt driver:<br/>domain/volume XML, rollback]
    K -->|libvirt RPC over<br/>unix socket| L[(libvirtd)]
    K --> CI[internal/cloudinit<br/>NoCloud seed ISO]
    L --> Q[QEMU/KVM guests]
```

| Package | Responsibility | Tested by |
|---|---|---|
| `internal/api` | HTTP routes, JSON in/out, bearer auth, request IDs, error → status mapping | `httptest` + in-memory fake hypervisor |
| `internal/vm` | Domain model, input validation, state transition rules, per-name locking | unit tests with in-memory fake |
| `internal/vm/vmtest` | In-memory `Hypervisor` fake shared by the tests above | n/a |
| `internal/kvm` | `Hypervisor` implemented on libvirt; builds domain/volume XML; undoes partial creates | unit tests with a fake libvirt client + integration tests against real libvirtd |
| `internal/cloudinit` | Builds a NoCloud `cidata` ISO (hostname, SSH keys) in pure Go | unit test reads the ISO back |
| `cmd/kvmctl` | Flags/env, logging, libvirt connection, graceful shutdown | manual / integration |

### Why pure-Go libvirt (`digitalocean/go-libvirt`)

It speaks libvirt's RPC protocol directly over the unix socket. No cgo and no `libvirt-dev`
headers are needed, so the binary is static and the Docker image can be distroless. It can also
reach a remote libvirtd over TCP/TLS/SSH later.

## Key decisions

1. **Only VMs kvmctl created are visible or changeable.** Every domain it defines carries a
   `<metadata>` element in its own XML namespace (`https://github.com/Satyam1023/kvmctl/v1`).
   Domains without it are invisible (404). Creating a VM whose name is taken by *any* domain gives
   409. This makes it safe to run on a host that already has hand-made VMs.
2. **Disks are thin qcow2 overlays** on a base image volume in the storage pool (`backingStore`).
   Create is fast and uses almost no space; the base image is never written to. The domain refers
   to disks by **file path** (`<disk type='file'>`), not `type='volume'`: on AppArmor hosts
   (Debian/Ubuntu) `virt-aa-helper` only adds the qcow2 backing chain to the VM's profile for file
   disks, so with volume disks QEMU gets "Permission denied" opening the base image. The
   integration test caught this on a real host.
3. **Cloud-init via NoCloud seed ISO**, built in memory and uploaded with `StorageVolUpload`, so
   the service never needs write access to the pool directory. It is attached as a read-only
   **virtio disk**, not a SATA CD-ROM: Debian's genericcloud kernel has no AHCI driver, so the
   guest never saw a CD-ROM and cloud-init silently disabled itself (found in the end-to-end demo
   by reading the serial console).
4. **Create is all-or-nothing.** Each step that makes a resource (disk volume, seed volume,
   domain definition) registers an undo; on any error the undos run in reverse. Undo only removes
   what *this* request created, so a racing request with the same name can't lose its volumes.
5. **Per-VM-name locks in the service** serialize operations on the same VM (e.g. delete racing a
   snapshot), while different VMs proceed in parallel.
6. **Internal qcow2 snapshots** (`virDomainSnapshotCreateXML`), including memory when running. The
   read-only seed disk is excluded from snapshots.
7. **Secure by default:** when bound to a non-loopback address, a bearer token is required (the
   server refuses to start without one unless `-insecure` is passed). Tokens are compared in
   constant time. Request bodies are capped at 1 MiB and unknown JSON fields are rejected.

## API (v1)

| Method & path | Result |
|---|---|
| `GET /healthz` | 200 if libvirtd answers (no auth) |
| `GET /v1/vms` | list VMs |
| `POST /v1/vms` | create → 201 + `Location` |
| `GET /v1/vms/{name}` | one VM, with IP addresses from DHCP leases |
| `DELETE /v1/vms/{name}` | force off, undefine, delete its volumes → 204 |
| `POST /v1/vms/{name}/start` | stopped → running |
| `POST /v1/vms/{name}/stop` | ACPI shutdown → 202; `?force=true` → power off → 200 |
| `POST /v1/vms/{name}/reboot` | ACPI reboot → 202 |
| `GET /v1/vms/{name}/snapshots` | list snapshots |
| `POST /v1/vms/{name}/snapshots` | create snapshot → 201 |
| `POST /v1/vms/{name}/snapshots/{snap}/revert` | revert → 200 |
| `DELETE /v1/vms/{name}/snapshots/{snap}` | delete → 204 |

Create request:

```json
{ "name": "web-1", "vcpus": 2, "memory_mib": 2048, "disk_gib": 20,
  "image": "debian-12-genericcloud-amd64.qcow2", "ssh_keys": ["ssh-ed25519 AAAA..."], "start": true }
```

Errors always look like `{"error": {"code": "not_found", "message": "..."}}`:

| Service error | HTTP | code |
|---|---|---|
| `ErrInvalid` | 400 | `invalid_argument` |
| (missing/bad token) | 401 | `unauthenticated` |
| `ErrNotFound` | 404 | `not_found` |
| `ErrConflict` | 409 | `already_exists` |
| `ErrInvalidState` | 409 | `failed_precondition` |
| anything else | 500 | `internal` (details only in the server log) |

### Validation

| Field | Rule | Default |
|---|---|---|
| `name` | DNS label: `^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$` | required |
| `vcpus` | 1–32 | 1 |
| `memory_mib` | 128–65536 | 1024 |
| `disk_gib` | 1–1024 (and ≥ the image's virtual size) | 10 |
| `image` | volume name in the pool, no `/` | empty = blank disk, no cloud-init |
| `ssh_keys` | each starts with `ssh-`, `ecdsa-` or `sk-` | none |
| `start` | bool | true |
| snapshot `name` | `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$` | required |

### State rules

| Action | Allowed from | Else |
|---|---|---|
| start | stopped, crashed | 409 `failed_precondition` |
| stop / reboot | running | 409 |
| stop `force` | running, paused, stopping | 409 |
| snapshot, revert, delete | any | n/a |

## Testing

- **Unit** (`go test ./...`): service rules, HTTP contract, domain/volume XML, create rollback,
  ownership filtering, cloud-init ISO contents. No libvirt needed; runs in CI.
- **Integration** (`go test -tags integration ./internal/kvm/...`): against the real
  `qemu:///system`. It makes its own tiny base volume, then runs the whole lifecycle (create →
  start → snapshot → revert → stop → delete) and checks no volumes are left behind. Every test
  resource is prefixed `kvmctl-it-`.

## Roadmap

1. `GET /v1/images` and image import from a URL (checksum-verified).
2. Prometheus `/metrics` (request latency, libvirt call errors, VM counts by state).
3. Domain lifecycle events (libvirt event stream) → server-sent events.
4. gRPC API alongside REST (same service layer).
5. Multiple hosts: remote libvirt over TLS, simple placement by free memory.
