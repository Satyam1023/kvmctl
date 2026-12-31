# Demo run

Output of [`scripts/demo.sh`](../scripts/demo.sh) against a real libvirtd (QEMU 7.2, libvirt 9.0, Debian host) with the official Debian 12 genericcloud image. Recorded 2026-12-31.

```console

==> kvmctl is up
$ curl http://127.0.0.1:8080/healthz
{"status":"ok"}

==> Create a Debian 12 VM with my SSH key
$ curl -X POST http://127.0.0.1:8080/v1/vms -d '{"name":"demo-web-1","vcpus":2,"memory_mib":1024,"disk_gib":10,"image":"debian-12-genericcloud-amd64.qcow2","ssh_keys":[...]}'
{
  "name": "demo-web-1",
  "uuid": "a878e59f-0438-4426-890b-66322542a3a4",
  "state": "running",
  "vcpus": 2,
  "memory_mib": 1024,
  "disk_gib": 10,
  "image": "debian-12-genericcloud-amd64.qcow2",
  "created_at": "2026-12-31T06:32:14Z",
  "ip_addresses": []
}

==> Wait for the guest to get an IP from DHCP
{
  "name": "demo-web-1",
  "state": "running",
  "ip_addresses": [
    "192.168.122.96"
  ]
}

==> SSH in (cloud-init installed the key)
ready 29s after the create call
$ ssh debian@192.168.122.96 'hostname; ...'
hostname: demo-web-1
os:       Debian GNU/Linux 12 (bookworm)
kernel:   6.1.0-59-cloud-amd64
cpus:     2
memory:   973 MiB
disk:     9.7G root filesystem

==> Snapshot the running VM
$ curl -X POST http://127.0.0.1:8080/v1/vms/demo-web-1/snapshots -d '{"name":"clean"}'
{
  "name": "clean",
  "description": "fresh boot",
  "state": "running",
  "created_at": "2026-12-31T06:32:42Z"
}

==> Make a change inside the guest
$ ssh debian@192.168.122.96 'echo oops > ~/after-snapshot.txt'
-rw-r--r-- 1 debian debian 5 Dec 31 06:32 /home/debian/after-snapshot.txt

==> Revert to the snapshot
$ curl -X POST http://127.0.0.1:8080/v1/vms/demo-web-1/snapshots/clean/revert
{
  "status": "reverted"
}
$ ssh debian@192.168.122.96 'ls ~/after-snapshot.txt'
ls: cannot access '/home/debian/after-snapshot.txt': No such file or directory

==> Delete the VM (disk overlay and seed ISO go with it; the base image stays)
$ curl -X DELETE http://127.0.0.1:8080/v1/vms/demo-web-1
HTTP 204
{
  "vms": []
}
```
