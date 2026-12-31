#!/usr/bin/env bash
# End-to-end demo: create a Debian VM through the kvmctl API, SSH into it, snapshot it,
# change something, revert, and delete it.
#
#   KVMCTL_TOKEN=... SSH_KEY=~/.ssh/kvmctl_demo ./scripts/demo.sh
#
# Needs a running kvmctl, jq, and the Debian cloud image in the storage pool (see README).
set -euo pipefail

URL=${KVMCTL_URL:-http://127.0.0.1:8080}
TOKEN=${KVMCTL_TOKEN:?set KVMCTL_TOKEN}
KEY=${SSH_KEY:?set SSH_KEY to a private key path; its .pub is injected}
IMAGE=${IMAGE:-debian-12-genericcloud-amd64.qcow2}
VM=${VM:-demo-web-1}

[[ -r $KEY && -r $KEY.pub ]] || {
	echo "SSH key $KEY (and $KEY.pub) not found. Make a dedicated one with:" >&2
	echo "  ssh-keygen -t ed25519 -N '' -C kvmctl-demo -f ~/.ssh/kvmctl_demo" >&2
	exit 1
}
command -v jq >/dev/null || { echo "jq is required" >&2; exit 1; }

bold=$'\e[1m'; dim=$'\e[2m'; reset=$'\e[0m'
step() { printf '\n%s==> %s%s\n' "$bold" "$*" "$reset"; }
show() { printf '%s$ %s%s\n' "$dim" "$*" "$reset"; }

api() { # api METHOD PATH [JSON]
	# --fail-with-body: print the API's error JSON, then exit non-zero so the demo stops.
	local args=(-sS --fail-with-body -X "$1" -H "Authorization: Bearer $TOKEN" "$URL$2")
	[[ $# -ge 3 ]] && args+=(-H 'Content-Type: application/json' -d "$3")
	curl "${args[@]}"
}

vm_ssh() {
	ssh -q -i "$KEY" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
		-o ConnectTimeout=5 "debian@$IP" "$@"
}

cleanup() { api DELETE "/v1/vms/$VM" >/dev/null 2>&1 || true; }
trap cleanup EXIT

step "kvmctl is up"
show "curl $URL/healthz"
curl -sS "$URL/healthz"

step "Create a Debian 12 VM with my SSH key"
body=$(jq -n --arg name "$VM" --arg image "$IMAGE" --arg key "$(cat "$KEY.pub")" \
	'{name: $name, vcpus: 2, memory_mib: 1024, disk_gib: 10, image: $image, ssh_keys: [$key]}')
show "curl -X POST $URL/v1/vms -d '{\"name\":\"$VM\",\"vcpus\":2,\"memory_mib\":1024,\"disk_gib\":10,\"image\":\"$IMAGE\",\"ssh_keys\":[...]}'"
start=$(date +%s)
api POST /v1/vms "$body" | jq .

step "Wait for the guest to get an IP from DHCP"
IP=""
for _ in $(seq 1 90); do
	IP=$(api GET "/v1/vms/$VM" | jq -r '.ip_addresses[0] // empty')
	[[ -n $IP ]] && break
	sleep 1
done
[[ -n $IP ]] || { echo "no IP after 90s"; exit 1; }
api GET "/v1/vms/$VM" | jq '{name, state, ip_addresses}'

step "SSH in (cloud-init installed the key)"
for _ in $(seq 1 60); do vm_ssh true 2>/dev/null && break; sleep 1; done
echo "${dim}ready $(($(date +%s) - start))s after the create call${reset}"
show "ssh debian@$IP 'hostname; ...'"
vm_ssh 'echo "hostname: $(hostname)"; . /etc/os-release; echo "os:       $PRETTY_NAME";
	echo "kernel:   $(uname -r)"; echo "cpus:     $(nproc)";
	echo "memory:   $(free -m | awk "/Mem:/{print \$2}") MiB";
	echo "disk:     $(df -h / | awk "NR==2{print \$2}") root filesystem"'

step "Snapshot the running VM"
show "curl -X POST $URL/v1/vms/$VM/snapshots -d '{\"name\":\"clean\"}'"
api POST "/v1/vms/$VM/snapshots" '{"name":"clean","description":"fresh boot"}' | jq .

step "Make a change inside the guest"
show "ssh debian@$IP 'echo oops > ~/after-snapshot.txt'"
vm_ssh 'echo oops > ~/after-snapshot.txt; ls -l ~/after-snapshot.txt'

step "Revert to the snapshot"
show "curl -X POST $URL/v1/vms/$VM/snapshots/clean/revert"
api POST "/v1/vms/$VM/snapshots/clean/revert" | jq .
for _ in $(seq 1 30); do vm_ssh true 2>/dev/null && break; sleep 1; done
show "ssh debian@$IP 'ls ~/after-snapshot.txt'"
vm_ssh 'ls ~/after-snapshot.txt 2>&1 || true'

step "Delete the VM (disk overlay and seed ISO go with it; the base image stays)"
show "curl -X DELETE $URL/v1/vms/$VM"
curl -sS -o /dev/null -w 'HTTP %{http_code}\n' -X DELETE -H "Authorization: Bearer $TOKEN" "$URL/v1/vms/$VM"
api GET /v1/vms | jq .
trap - EXIT
