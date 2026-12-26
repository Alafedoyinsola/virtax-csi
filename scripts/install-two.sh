#!/usr/bin/env bash
# Puts a virtax of two servers on this host: the host itself is worker-0 and the control node, and a virtual machine is
# worker-1. Their pool is a file that the host serves over NVMe/TCP. Only for a host you can throw away.
# The virtual machine can be frozen, which is a server that says nothing: echo stop | sudo socat - UNIX:/run/worker-1.monitor
set -euo pipefail
version=${VIRTAX_VERSION:-0.1.21}
files=https://storage.googleapis.com/virtax-releases
installer=virtax-install-linux-x86_64
image=https://cloud-images.ubuntu.com/releases/26.04/release/ubuntu-26.04-server-cloudimg-amd64.img
step() { printf '\n-- %s (%s s)\n' "$*" "$SECONDS"; }

step "this host"
grep -m1 "model name" /proc/cpuinfo
# On the runners with an AMD processor, 0 of 12 machines came up on worker-1 in 30 s. With Intel's it was 24 of 24.
grep -q GenuineIntel /proc/cpuinfo || { echo "::error::this host is not Intel's, and machines hardly start in a virtual machine on it: run this again"; exit 1; }
echo "kernel $(uname -r), $(nproc) processors, nested: $(cat /sys/module/kvm_*/parameters/nested)"; free -h; df -h /
card=$(ip -4 -j route get 1.1.1.1 | jq -r '.[0].dev')
sudo apt-get update -qq
sudo apt-get install -yqq qemu-system-x86 qemu-utils cloud-image-utils socat "linux-modules-extra-$(uname -r)" >/dev/null 2>&1 ||
  sudo apt-get install -yqq qemu-system-x86 qemu-utils cloud-image-utils socat >/dev/null
curl -fsSL --retry 3 -o /tmp/ubuntu.img "$image" & download=$!

step "the network of the two servers"
sudo ip link add servers type bridge; sudo ip link set servers up
for a in 1 10 20; do sudo ip addr add 10.9.0.$a/24 dev servers; done # the target and the way out, ctl-0, worker-0
sudo ip tuntap add worker-1 mode tap; sudo ip link set worker-1 master servers up
sudo sysctl -qw net.ipv4.ip_forward=1 net.ipv4.conf.all.rp_filter=2
sudo iptables -t nat -I POSTROUTING -s 10.9.0.0/24 ! -d 10.9.0.0/24 -o "$card" -j MASQUERADE
for net in 10.9.0.0/24 10.64.0.0/10; do sudo iptables -I FORWARD -s $net -j ACCEPT; sudo iptables -I FORWARD -d $net -j ACCEPT; done

step "the pool, over NVMe/TCP"
sudo modprobe -a nvmet nvmet-tcp nvme-tcp
sudo truncate -s 1T /var/lib/pool.img
# Over a loop device: nvmet's own buffered files (buffered_io) refused reads now and then, and machines hung on them.
pool=$(sudo losetup --find --show --direct-io=on /var/lib/pool.img)
nqn=nqn.2026-12.test:pool nguid=ce523a37-6d45-4c82-8c87-26be7a23ffe0
sudo bash -euc "
  cd /sys/kernel/config/nvmet
  mkdir subsystems/$nqn; echo 1 > subsystems/$nqn/attr_allow_any_host
  mkdir subsystems/$nqn/namespaces/1; cd subsystems/$nqn/namespaces/1
  echo $nguid > device_nguid; echo $pool > device_path; echo 1 > enable
  cd /sys/kernel/config/nvmet; mkdir ports/1; cd ports/1
  echo ipv4 > addr_adrfam; echo tcp > addr_trtype; echo 10.9.0.1 > addr_traddr; echo 4420 > addr_trsvcid
  ln -s /sys/kernel/config/nvmet/subsystems/$nqn subsystems/$nqn"

step "worker-1"
mkdir -p ~/.ssh; chmod 700 ~/.ssh; chmod go-w ~
[ -f ~/.ssh/id_ed25519 ] || ssh-keygen -q -t ed25519 -N '' -f ~/.ssh/id_ed25519
cat ~/.ssh/id_ed25519.pub >> ~/.ssh/authorized_keys; chmod 600 ~/.ssh/authorized_keys
sudo systemctl start ssh
wait $download; sudo cp /tmp/ubuntu.img /var/lib/worker-1.img; sudo qemu-img resize -q /var/lib/worker-1.img 40G
cat > /tmp/user.yaml <<Y
#cloud-config
hostname: worker-1
users: [{ name: ubuntu, sudo: "ALL=(ALL) NOPASSWD:ALL", shell: /bin/bash, ssh_authorized_keys: ["$(cat ~/.ssh/id_ed25519.pub)"] }]
Y
cat > /tmp/network.yaml <<'Y'
version: 2
ethernets: { card: { match: { macaddress: "52:54:00:09:00:21" }, set-name: eth0, addresses: [10.9.0.21/24], nameservers: { addresses: [1.1.1.1, 8.8.8.8] }, routes: [{ to: default, via: 10.9.0.1 }] } }
Y
cloud-localds -N /tmp/network.yaml /tmp/seed.img /tmp/user.yaml
sudo qemu-system-x86_64 -name worker-1 -enable-kvm -cpu host -smp "${WORKER_CPUS:-3}" -m "${WORKER_MEMORY:-6G}" -daemonize -display none \
  -serial file:/var/log/worker-1.log -monitor unix:/run/worker-1.monitor,server,nowait \
  -drive file=/var/lib/worker-1.img,if=virtio,cache=unsafe -drive file=/tmp/seed.img,if=virtio,format=raw \
  -netdev tap,id=n,ifname=worker-1,script=no,downscript=no -device virtio-net-pci,netdev=n,mac=52:54:00:09:00:21
for _ in $(seq 120); do ssh-keyscan -T 2 10.9.0.21 2>/dev/null | grep -q ed25519 && break; sleep 1; done
ssh-keyscan -H 10.9.0.10 10.9.0.20 10.9.0.21 >> ~/.ssh/known_hosts 2>/dev/null
ssh ubuntu@10.9.0.21 'sudo cloud-init status --wait >/dev/null; uname -r; ls -l /dev/kvm; free -h | head -2'
# The host module is built there, and the pool is reached from there.
ssh ubuntu@10.9.0.21 'sudo apt-get update -qq; sudo DEBIAN_FRONTEND=noninteractive apt-get install -yqq "linux-headers-$(uname -r)" "linux-modules-extra-$(uname -r)" >/dev/null 2>&1 || sudo DEBIAN_FRONTEND=noninteractive apt-get install -yqq "linux-headers-$(uname -r)" >/dev/null; sudo modprobe nvme-tcp && echo "nvme-tcp is there"'

step "virtax"
curl -fsSLO --retry 3 "$files/releases/$version/$installer"
curl -fsSLO --retry 3 "$files/releases/$version/SHA256SUMS"
grep " $installer\$" SHA256SUMS | sha256sum -c; chmod +x "$installer"
cat > cluster.toml <<T
[release]
url = "$files"
version = "$version"

[cluster]
name_servers = ["1.1.1.1", "8.8.8.8"]

[cluster.worker.storage.target]
paths = ["10.9.0.1:4420"]
subsystem = "$nqn"

[cluster.worker.storage.pools.shared]
nguid = "$nguid"

[[control]]
name = "ctl-0"
ssh = "$USER@10.9.0.10"
at = "10.9.0.10"

[[worker]]
name = "worker-0"
ssh = "$USER@10.9.0.20"
at = "10.9.0.20"
outside = "$card"
storage.target.host_nqn = "nqn.2026-12.test:worker-0"
storage.target.host_id = "9927973b-576a-4b2a-a9dc-46476fbd21e1"

[[worker]]
name = "worker-1"
ssh = "ubuntu@10.9.0.21"
at = "10.9.0.21"
outside = "eth0"
storage.target.host_nqn = "nqn.2026-12.test:worker-1"
storage.target.host_id = "4b1f0c2e-8d7a-4e95-b3c6-1a2d9e8f7c60"
T
"./$installer" up cluster.toml
curl -fsSL --retry 3 "$files/install-vx.sh" | VIRTAX_VERSION=$version sh
step "done"
