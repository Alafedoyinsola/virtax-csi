#!/usr/bin/env bash
# Makes the disk that the mirror trial's machines boot from: Ubuntu 24.04 with DRBD and PostgreSQL in it, as one raw file.
# virtax's own kernel has no way to a disk on another machine, so these machines bring their own (vx machine create --kind efi).
# usage: mirror-image.sh DIRECTORY   leaves node.raw there, and beside it the key that opens it. For a trial, and nothing else.
set -euo pipefail
to=$1; mkdir -p "$to/www"; raw=$to/www/node.raw root=$to/root
url=https://cloud-images.ubuntu.com/releases/noble/release/ubuntu-24.04-server-cloudimg-amd64.img
step() { printf '\n-- image: %s (%s s)\n' "$*" "$SECONDS"; }

step "download"
for tool in qemu-img growpart; do command -v $tool >/dev/null || { echo "$tool is missing: it needs qemu-utils and cloud-guest-utils" >&2; exit 1; }; done
curl -fsSL --retry 3 -o "$to/noble.img" "$url"
[ -f "$to/key" ] || ssh-keygen -q -t ed25519 -N '' -C trial -f "$to/key"

step "room"
qemu-img convert -O raw "$to/noble.img" "$raw"; rm "$to/noble.img"; truncate -s 4G "$raw"
loop=$(sudo losetup --find --show --partscan "$raw"); sudo udevadm settle
sudo growpart "$loop" 1; sudo udevadm settle
sudo e2fsck -pf "${loop}p1" || [ $? = 1 ]; sudo resize2fs "${loop}p1" 2>&1 | tail -1
mkdir -p "$root"; sudo mount "${loop}p1" "$root"; sudo mount "${loop}p16" "$root/boot"
# Private, so that what is mounted and unmounted in here stays in here.
for d in dev proc sys; do sudo mount --bind --make-private /$d "$root/$d"; done
# With all that is mounted below: something that runs in there mounts efivarfs under its /sys, and that would hold it.
out() { local try; for try in 1 2 3 4 5; do sudo umount -R "$root" && sudo losetup -d "$loop" && return; sleep 1; done; return 1; }
trap 'grep " $root" /proc/self/mounts; out' EXIT

step "what goes in"
sudo rm -f "$root/etc/resolv.conf"; sudo cp -L /etc/resolv.conf "$root/etc/resolv.conf"
printf '#!/bin/sh\nexit 101\n' | sudo tee "$root/usr/sbin/policy-rc.d" >/dev/null; sudo chmod +x "$root/usr/sbin/policy-rc.d"
sudo chroot "$root" bash -euo pipefail <<'C'
export DEBIAN_FRONTEND=noninteractive
kernel=$(ls /lib/modules | sort -V | tail -1)
mkdir -p /run/lock # /var/lock leads there, and drbd-utils does not unpack while it leads nowhere
apt-get update -qq
apt-get install -yqq --no-install-recommends "linux-modules-extra-$kernel" drbd-utils postgresql-16 >/tmp/apt.log 2>&1 || { tail -30 /tmp/apt.log; exit 1; }
depmod "$kernel"
echo "kernel $kernel; $(modinfo -k "$kernel" -F version drbd | sed 's/^/drbd /'); $(dpkg-query -W -f '${Package} ${Version}; ' drbd-utils postgresql-16)"
pg_dropcluster 16 main || true
printf 'global { usage-count no; }\n' > /etc/drbd.d/global_common.conf # it would tell its makers of each installation
apt-get clean; rm -rf /var/lib/apt/lists/* /tmp/apt.log
# It asks for its address and is opened with the trial's key; nothing else is to happen when it starts.
touch /etc/cloud/cloud-init.disabled
printf 'network:\n  version: 2\n  ethernets:\n    all: { match: { name: "e*" }, dhcp4: true }\n' > /etc/netplan/50-trial.yaml; chmod 600 /etc/netplan/*.yaml
ssh-keygen -A >/dev/null; install -d -m 700 /root/.ssh; echo drbd > /etc/modules-load.d/drbd.conf
systemctl disable -q postgresql drbd 2>/dev/null || true
systemctl mask -q snapd.service snapd.socket snapd.seeded.service apt-daily.timer apt-daily-upgrade.timer unattended-upgrades.service multipathd.service multipathd.socket ModemManager.service udisks2.service
truncate -s 0 /etc/machine-id
C
# Runs a script that comes in on its standard input, with the arguments given, and nothing left on its own standard input.
printf '#!/bin/bash\nf=$(mktemp); cat > "$f"; bash "$f" "$@" < /dev/null; e=$?; rm -f "$f"; exit $e\n' | sudo tee "$root/usr/local/bin/script" >/dev/null
sudo chmod +x "$root/usr/local/bin/script"
sudo install -m 600 "$to/key.pub" "$root/root/.ssh/authorized_keys"
sudo rm "$root/usr/sbin/policy-rc.d" "$root/etc/resolv.conf"; sudo ln -s ../run/systemd/resolve/stub-resolv.conf "$root/etc/resolv.conf"
sudo fstrim "$root" || true
sync; out; trap - EXIT
step "done: $(du -h "$raw" | cut -f1) of $(du -h --apparent-size "$raw" | cut -f1)"
