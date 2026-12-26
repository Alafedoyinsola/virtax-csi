#!/usr/bin/env bash
# Facts the driver's design rests on: can a machine reach the API, and which names and labels does virtax take?
set -Euo pipefail
. "$(dirname "$0")/lib.sh"
net=$(vx network create --name probe --json | id)
base=$(vx disk from-image docker.io/library/alpine:3.22 --name base --json | id); vx disk wait "$base" >/dev/null
m=$(vx machine create "$base" --name probe-1 --net "eth0=$net" --wait --json -- sleep 86400 | id)
try() { vx machine exec "$m" -- sh -c "$1" 2>&1 | tr -d '\r'; }
note "A machine reaches the API at the server's address" "$(try "nc -zvw 3 $VIRTAX_API 7400 && echo yes || echo no")"
note "A machine reaches the internet" "$(try 'nc -zvw 3 1.1.1.1 443 && echo yes || echo no')"
note "Host name" "$(try hostname)"
note "Anything inside that names the machine's id" "$(try "grep -rlsE '$m' /proc/cmdline /proc/1/environ /run /etc /sys/class/dmi/id 2>/dev/null | head; echo end")"
note "Programs of the image's own path: mkfs, blkid" "$(try 'which mkfs.ext4 blkid; grep -E "ext4|xfs|btrfs" /proc/filesystems')"

disk=$(vx disk create 1G --name d --json | id); vx disk wait "$disk" >/dev/null
name=${disk#dsk_}
if out=$(vx machine plug "$m" block "$name" "$disk" 2>&1); then
  within 10 dev "$m" "$name" && pass "A disk's id without dsk_ is a name and a whole serial" "$name at $(dev "$m" "$name")" || fail "A disk's id without dsk_ is a whole serial" "not seen"
else fail "A disk's id without dsk_ is a name" "$out"; fi

long=$(printf 'x%.0s' {1..128})
note "A label's value of 128 characters" "$(vx disk create 1G --name l --label "csi.virtax.dev/volume=$long" --json 2>&1 | jq -c '.labels' 2>&1)"
note "A disk's name of 128 characters" "$(vx disk create 1G --name "$long" --json 2>&1 | head -3)"
note "Two disks of one name" "$(vx disk create 1G --name d --json 2>&1 | jq -r .id)"

say "how many disks, given time"
for n in $(seq 1 34); do
  x=$(vx disk create 1G --name many --json | id); vx disk wait "$x" >/dev/null 2>&1
  vx machine plug "$m" block "${x#dsk_}" "$x" >/dev/null 2>&1 || { note "Plug refused" "at $n"; break; }
done
sleep 10
note "Disks seen inside, boot and all, after 10 s" "$(try 'ls -d /sys/block/vd* | wc -l'); virtax says: $(vx machine get "$m" | grep -i waiting)"
finish
