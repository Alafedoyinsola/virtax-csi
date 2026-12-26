#!/usr/bin/env bash
# Does a virtax disk behave the way a CSI driver needs, with nobody but the driver mounting it?
set -Euo pipefail
. "$(dirname "$0")/lib.sh"
# Mounts made in one `vx machine exec` are not there in the next, so run beside the machine's own command.
on() { local m=$1; shift; vx machine exec "$m" -- sh -c 'exec nsenter -t "$(pgrep -o -f "sleep 86400")" -m sh -c "$1"' sh "$*"; }

say "two machines"
base=$(vx disk from-image docker.io/library/alpine:3.22 --name base --json | id); vx disk wait "$base" >/dev/null
boot() {
  local d; d=$(vx disk copy "$base" --name "$1-boot" --json | id); vx disk wait "$d" >/dev/null
  vx machine create "$d" --name "$1" --net "eth0=$net" --wait --json -- sleep 86400 | id
}
net=$(vx network create --name spike --json | id)
a=$(boot a) && b=$(boot b) || { echo "no machines"; exit 1; }
for m in "$a" "$b"; do on "$m" 'apk add -q e2fsprogs e2fsprogs-extra' || { echo "no e2fsprogs"; exit 1; }; done

space() { vx machine exec "$a" -- readlink /proc/self/ns/mnt | tr -d '\r\n'; }
note "Mount namespaces" "one exec $(space), the next $(space), the machine's command $(on "$a" 'readlink /proc/self/ns/mnt' | tr -d '\r\n')"

say "plug a blank disk without --mount"
disk=$(vx disk create 1G --name vol --json | id); vx disk wait "$disk" >/dev/null
t=$(now); out=$(vx machine plug "$a" block vol "$disk" 2>&1) || fail "plug without --mount" "$out"
if within 20 dev "$a" vol; then pass "A plugged disk is found by its serial" "$(dev "$a" vol) after $(($(now) - t)) ms"
else fail "A plugged disk is found by its serial" "$(on "$a" 'grep . /sys/block/*/serial; ls /dev/vd*' 2>&1)"; finish; exit 1; fi
d=$(dev "$a" vol)
is "Init leaves it unmounted" 0 "$(on "$a" "grep -c '^$d ' /proc/mounts" | tr -d '\r\n')"
is "It has the size asked for" 1073741824 "$(on "$a" "blockdev --getsize64 $d" | tr -d '\r\n')"
note "/dev/disk/by-id inside an oci machine" "$(on "$a" 'ls /dev/disk/by-id 2>&1' || true)"

say "format, mount, write"
if out=$(on "$a" "mkfs.ext4 -q $d && mkdir -p /v && mount $d /v && echo one > /v/f && sync" 2>&1); then pass "A program can format and mount it" ok
else fail "A program can format and mount it" "$out"; finish; exit 1; fi

say "grow while mounted"
vx disk grow "$disk" 2G >/dev/null
bigger() { [ "$(on "$a" "blockdev --getsize64 $d" | tr -d '\r\n')" = 2147483648 ]; }
if within 20 bigger; then pass "A mounted disk grows" "2 GiB seen"; else fail "A mounted disk grows" "$(on "$a" "blockdev --getsize64 $d")"; fi
note "resize2fs by the driver" "$(on "$a" "resize2fs $d 2>&1 | tail -1; df -h /v | tail -1" || true)"
is "The mount is still there in a later command" "$d" "$(on "$a" "grep ' /v ' /proc/mounts | cut -d' ' -f1" | tr -d '\r\n')"

say "one machine at a time"
if out=$(vx machine plug "$b" block vol "$disk" 2>&1); then fail "A disk in use is refused to another machine" "accepted"; else pass "A disk in use is refused to another machine" "$out"; fi
if out=$(vx machine plug "$a" block vol "$disk" 2>&1); then note "Plugging the same disk again" "accepted: $out"; else note "Plugging the same disk again" "exit $?: $out"; fi

say "copy while mounted"
t=$(now); if copy=$(vx disk copy "$disk" --name vol-copy --json | id) && vx disk wait "$copy" >/dev/null; then
  pass "A disk in use can be copied" "$(($(now) - t)) ms"; else fail "A disk in use can be copied" "refused"; fi

say "unplug cleanly, plug into the other machine"
on "$a" 'echo two > /v/f; umount /v'
t=$(now); vx machine unplug "$a" vol >/dev/null
if within 20 gone "$a" vol; then pass "An unmounted disk leaves" "$(($(now) - t)) ms"; else fail "An unmounted disk leaves" "$(vx machine get "$a")"; fi
if out=$(vx machine unplug "$a" vol 2>&1); then note "Unplugging twice" "accepted"; else note "Unplugging twice" "$out"; fi
t=$(now); if within 30 vx machine plug "$b" block vol "$disk" && within 20 dev "$b" vol; then pass "It plugs into another machine" "$(($(now) - t)) ms"
else fail "It plugs into another machine" "$(vx machine plug "$b" block vol "$disk" 2>&1)"; fi
on "$b" "mkdir -p /v && mount $(dev "$b" vol) /v"
is "Its data came along" two "$(on "$b" 'cat /v/f' | tr -d '\r\n')"
if [ -n "${copy:-}" ] && vx machine plug "$b" block copy "$copy" >/dev/null && within 20 dev "$b" copy; then
  on "$b" "mkdir -p /c && mount $(dev "$b" copy) /c"
  is "The copy holds the moment it was made" one "$(on "$b" 'cat /c/f' | tr -d '\r\n')"; fi

say "the machine that has it dies"
on "$b" 'echo three > /v/f; sync'
t=$(now); vx machine stop "$b" --force --wait >/dev/null 2>&1
if out=$(vx machine plug "$a" block vol "$disk" 2>&1); then pass "A stopped machine's disk is free at once" "$out"
else note "A stopped machine still holds its disk" "$out"
  vx machine unplug "$b" vol >/dev/null 2>&1
  if within 30 vx machine plug "$a" block vol "$disk"; then pass "Unplugging from a stopped machine frees it" "$(($(now) - t)) ms since the stop"
  else fail "Unplugging from a stopped machine frees it" "$(vx machine plug "$a" block vol "$disk" 2>&1)"; fi; fi
within 20 dev "$a" vol; on "$a" "mount $(dev "$a" vol) /v"
is "What was synced before the stop is there" three "$(on "$a" 'cat /v/f' | tr -d '\r\n')"

say "unplug while a program has a file open"
on "$a" 'sleep 600 < /v/f >/dev/null 2>&1 & echo started'
vx machine unplug "$a" vol >/dev/null 2>&1
if within 15 gone "$a" vol; then note "Unplug with an open file" "the disk leaves anyway: the driver must unmount first"
else note "Unplug with an open file" "stays: $(vx machine get "$a" | grep -i waiting)"; fi

say "names and numbers"
for name in "$(printf 'n%.0s' {1..20})" dsk-0123456789abcdef0123 "$(printf 'l%.0s' {1..40})"; do
  x=$(vx disk create 1G --name long --json | id); vx disk wait "$x" >/dev/null
  if out=$(vx machine plug "$a" block "$name" "$x" 2>&1); then sleep 1.5; note "A name of ${#name} characters" "serials: $(on "$a" 'for b in /sys/block/vd*; do echo $(cat $b/serial); done' | tr '\n' ' ')"; vx machine unplug "$a" "$name" >/dev/null 2>&1
  else note "A name of ${#name} characters" "refused: $out"; fi
done
n=0; while [ $n -lt 40 ]; do
  x=$(vx disk create 1G --name "many-$n" --json | id); vx disk wait "$x" >/dev/null
  out=$(vx machine plug "$a" block "m$n" "$x" 2>&1) || break; n=$((n + 1)); done
sleep 2; note "Disks one machine takes" "$n plugged and accepted, $(on "$a" 'for b in /sys/block/vd*; do echo $(cat $b/serial); done | grep -c "^m[0-9]"' | tr -d '\r\n') seen$([ $n -lt 40 ] && echo "; then: $out")"
finish
