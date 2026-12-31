#!/usr/bin/env bash
# Can a volume be kept on two virtax servers at once, so that it outlives one of them (scripts/install-two.sh)?
# A disk on each server, DRBD between them, and a database on top. DRBD confirms a write when both disks have it. When the
# two lose sight of each other, writes are held until a third machine has said which one may go on alone, and it says so
# to one of them only. (In the driver, Kubernetes would be asked instead.)
# usage: mirror.sh power  DIRECTORY   the database's server loses its power, and the database goes on from the other disk
#        mirror.sh cutoff DIRECTORY   it is cut off from everybody but writes on, and may confirm nothing by itself
#        DIRECTORY is where scripts/mirror-image.sh has put the image and its key
set -Euo pipefail
. "$(dirname "$0")/lib.sh"
part=$1 dir=$2
declare -A m

inside() { timeout "${limit:-60}" vx machine exec "$client" "$@"; }             # the third machine
on() { inside --input -- ssh "$1" script "${@:2}"; }                           # a node: runs the script that comes in
ask() { inside -- ssh "$1" "$2" 2>/dev/null </dev/null | tr -d '\r'; }         # a node: the answer to one command
sql() { inside -- psql "host=10.64.8.$1 port=$2 user=postgres connect_timeout=3" -qAtc "$3" </dev/null 2>/dev/null | tr -d '\r'; }
lines() { inside -- sh -c "wc -l < $1" </dev/null 2>/dev/null | tr -dc 0-9; }
give_up() {
  fail "$1" "$2"; vx machine list; limit=20
  for n in a b; do
    echo "-- $n"; on "$n" <<'E'
cat /proc/drbd; dmesg | grep -iE 'drbd|I/O error|ext4' | tail -n 30; journalctl --no-pager -n 15 -u 'db-*' | cut -c1-200; uptime
E
    [ -z "${m[$n]:-}" ] || timeout 6 vx machine console "${m[$n]}" </dev/null 2>&1 | tail -n 15 | cut -c1-200
  done
  finish; exit 1
}

say "the machines"
trap 'kill $(jobs -p) 2>/dev/null' EXIT
sha256sum < "$dir/node.raw" > /tmp/sum & summed=$!
net=$(vx network create --name mirror --json | id); t=$(now)
base=$(vx disk from-image docker.io/library/postgres:17-alpine --name client --json | id)
timeout 120 vx disk wait "$base" >/dev/null
client=$(timeout 120 vx machine create "$base" --name client --on worker-0 --memory 512M --net "eth0=$net:10.64.8.5" --wait --json -- sleep 86400 | id)
[ -n "$client" ] || { fail "The third machine starts" "it does not"; finish; exit 1; }
inside -- apk add -q openssh-client zstd coreutils util-linux >/dev/null || { fail "The third machine gets its tools" "it does not"; finish; exit 1; }
# virtax fetches a disk only from a public address, so the image goes in through the third machine. A new disk is not
# blank, it has an ext4 on it. So it is made blank first, and what is in it is compared afterwards.
system=$(vx disk create 4G --name system --json | id); vx disk wait "$system" >/dev/null
vx machine plug "$client" block system "$system" >/dev/null; within 20 dev "$client" system; to=$(dev "$client" system)
limit=300; zstd -q -1 -T0 -c "$dir/node.raw" | inside --input -- sh -c "blkdiscard -f -z $to && zstd -dcq | dd of=$to bs=4M iflag=fullblock conv=sparse,fsync 2>/dev/null"
wait $summed; is "The image is in" "$(cut -c1-16 /tmp/sum)" "$(inside -- sh -c "sha256sum < $to" </dev/null | cut -c1-16)"; limit=60
[ $bad = 0 ] || { finish; exit 1; }
vx machine unplug "$client" system >/dev/null; within 20 gone "$client" system
# Its server first writes the rest of it to the pool, and until then it can be neither copied nor plugged in elsewhere.
copies() { local d; d=$(vx disk copy "$system" --name "$1-boot" --json 2>/tmp/why | id) && [[ $d = dsk_* ]] && echo "$d" > "/tmp/$1-boot"; }
for n in a b; do within 150 copies $n || { fail "The disks to start from" "$(cat /tmp/why)"; finish; exit 1; }; done
note "The disks to start from" "$((($(now) - t) / 1000)) s"
start() { # node, server, last part of its address, more blocks
  local boot data
  boot=$(cat "/tmp/$1-boot"); vx disk wait "$boot" >/dev/null
  data=$(vx disk create 1G --name "$1-mirror" --json | id); vx disk wait "$data" >/dev/null
  timeout 180 vx machine create "$boot" --kind efi --name "$1" --on "$2" --cpus 2 --memory 1536M --block "mirror=$data" "${@:4}" --net "eth0=$net:10.64.8.$3" --wait --json | id
}
plain=$(vx disk create 1G --name plain --json | id); vx disk wait "$plain" >/dev/null
t=$(now); m[a]=$(start a worker-1 11 --block "plain=$plain"); m[b]=$(start b worker-0 12)
[ -n "${m[a]}" ] && [ -n "${m[b]}" ] || give_up "Machines with a system of their own start" "a: '${m[a]}', b: '${m[b]}'"
inside --input -- sh -c 'mkdir -p /root/.ssh; cat > /root/.ssh/key; chmod 600 /root/.ssh/key' < "$dir/key"
inside --input -- sh -c 'cat > /root/.ssh/config' <<'E'
Host a
  HostName 10.64.8.11
Host b
  HostName 10.64.8.12
Host *
  User root
  IdentityFile /root/.ssh/key
  BatchMode yes
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
  LogLevel ERROR
  ConnectTimeout 4
  ServerAliveInterval 3
  ServerAliveCountMax 4
E
opens() { [ "$(limit=10 ask "$1" 'echo in')" = in ]; }
for n in a b; do within 300 opens $n || give_up "Machines with a system of their own start" "$n does not let us in after 300 s"; done
pass "Machines with a system of their own start" "a on worker-1, b on worker-0, in $((($(now) - t) / 1000)) s; kernel $(ask a 'uname -r')"

say "who may go on alone"
inside --input -- sh -c 'cat > /decide; chmod +x /decide' <<'E'
#!/bin/sh
# The first to ask is the one that may, for good. To make a directory succeeds once, whoever asks at the same time.
read -r who || exit
mkdir /granted 2>/dev/null && echo "$who" > /granted/to
cat /granted/to 2>/dev/null
E
limit=1500 inside -- nc -lk -p 9000 -e /decide >/dev/null 2>&1 </dev/null &
granted() { inside -- sh -c 'cat /granted/to 2>/dev/null || echo nobody' </dev/null | tr -d '\r\n'; }

say "one disk out of two"
for n in a b; do
  on $n $n <<'E' || give_up "DRBD starts on $n" "it does not"
set -e
hostname "$1"; echo "$1" > /etc/hostname; printf '10.64.8.11 a\n10.64.8.12 b\n' >> /etc/hosts
cat > /usr/local/sbin/may-i <<'A'
#!/bin/bash
# DRBD calls this when it has lost the other node, and holds all writes until it is answered.
# 4 is: the other one is out of date from now on. Anything else is no answer, and the writes stay held.
answer=$(timeout 5 bash -c 'exec 3<>/dev/tcp/10.64.8.5/9000; uname -n >&3; head -n 1 <&3' 2>/dev/null)
logger -t may-i "asked, and the answer was '$answer'"
[ "$answer" = "$(uname -n)" ] && exit 4
exit 1
A
chmod +x /usr/local/sbin/may-i
cat > /etc/drbd.d/db.res <<'R'
resource db {
  device /dev/drbd0; meta-disk internal; disk /dev/disk/by-id/virtio-mirror;
  net { protocol C; verify-alg crc32c; timeout 40; ping-int 5; ping-timeout 20; connect-int 5; }
  disk { fencing resource-and-stonith; c-plan-ahead 0; resync-rate 100M; }
  handlers { fence-peer "/usr/local/sbin/may-i"; }
  on a { address 10.64.8.11:7789; }
  on b { address 10.64.8.12:7789; }
}
R
# A new disk of virtax's has an ext4 on it, another one on each. All zeros, the two are the same.
blkdiscard -f -z /dev/disk/by-id/virtio-mirror
modprobe drbd; yes yes | drbdadm create-md db >/dev/null 2>&1; drbdadm up db
sync -f /etc
E
done
connected() { [ "$(ask a 'drbdadm cstate db')" = Connected ]; }
within 40 connected || give_up "The two disks find each other" "$(ask a 'drbdadm cstate db')"
# Both are all zeros, so there is nothing to copy first.
ask a 'drbdadm new-current-uuid --clear-bitmap db || drbdadm -- --clear-bitmap new-current-uuid db'
whole() { [ "$(ask "${1:-a}" 'drbdadm dstate db')" = UpToDate/UpToDate ]; }
within 30 whole || give_up "The two disks are one" "$(ask a 'drbdadm dstate db')"
pass "The two disks are one" "$(ask a 'drbdadm role db; drbdadm dstate db' | tr '\n' ' ')"

say "a database on it, and another on a plain disk"
limit=150 on a <<'E' || give_up "The databases start" "they do not"
set -e
bin=/usr/lib/postgresql/16/bin
drbdadm primary db
make() { # name, device, port
  mkfs.ext4 -q -F -E nodiscard "$2"; mkdir -p "/srv/$1"; mount "$2" "/srv/$1"; install -d -o postgres -m 700 "/srv/$1/data"
  runuser -u postgres -- $bin/initdb -D "/srv/$1/data" -U postgres -A trust >/dev/null
  printf "listen_addresses = '*'\nport = $3\nshared_buffers = 32MB\n" >> "/srv/$1/data/postgresql.conf"
  echo 'host all all 10.64.0.0/10 trust' >> "/srv/$1/data/pg_hba.conf"; sync -f "/srv/$1"
  systemd-run -q --unit="db-$1" -p User=postgres $bin/postgres -D "/srv/$1/data"
  for _ in $(seq 60); do $bin/pg_isready -q -h 127.0.0.1 -p "$3" && break; sleep 0.5; done
  psql -h 127.0.0.1 -p "$3" -U postgres -qc 'create table kept (n int primary key)' -c 'create table own (n int primary key)'
}
make mirror /dev/drbd0 5432
make plain /dev/disk/by-id/virtio-plain 5433
E
verified() { [ "$(ask a 'drbdadm cstate db')" = Connected ]; }
same() { # when: compares every block of the one with the other's
  local differ compared
  ask a 'sync; drbdadm verify db'; sleep 1
  within 90 verified || give_up "The two disks are compared, $1" "$(ask a 'cat /proc/drbd')"
  differ=$(ask a "sed -nE 's/.* oos:([0-9]+).*/\\1/p' /proc/drbd"); compared=$(ask a "dmesg | grep -oE 'Online verify done.*' | tail -n 1")
  if [ "$differ" = 0 ] && [ -n "$compared" ]; then pass "The two disks are the same, block for block, $1" "$compared"; else fail "The two disks are the same, block for block, $1" "KiB that differ: '$differ'; $compared"; fi
}
same "before anything is broken"
# Writes one row after the other and notes each number when the database has confirmed it, and not before.
inside --input -- sh -c 'cat > /write' <<'E'
seq 1 5000000 | sed 's/.*/insert into kept values (&) returning n;/' | psql "host=$1 port=$2 user=postgres connect_timeout=5 keepalives_idle=2 keepalives_interval=1 keepalives_count=3 tcp_user_timeout=5000" -qAt -v ON_ERROR_STOP=1 > "/confirmed-$3" 2> "/refused-$3"
E
limit=900 inside -- sh /write 10.64.8.11 5432 mirror >/dev/null 2>&1 </dev/null &
[ "$part" != power ] || limit=900 inside -- sh /write 10.64.8.11 5433 plain >/dev/null 2>&1 </dev/null &
# The same from inside a, where nobody has to reach it, with the time of each. And a clock that shows whether a is alive.
[ "$part" != cutoff ] || on a <<'E'
systemd-run -q --unit=own bash -c "seq 1 5000000 | sed 's/.*/insert into own values (&) returning n;/' | stdbuf -oL psql -h 127.0.0.1 -U postgres -qAt -v ON_ERROR_STOP=1 | while read -r n; do echo \$n \$(date +%s); done > /root/own"
systemd-run -q --unit=alive bash -c 'while :; do date +%s; sleep 1; done > /root/alive'
E
count() { sql "$1" "$2" 'select count(*) from kept'; }
some() { [ "$(count 11 5432)" -gt 20 ]; }
within 60 some || give_up "Somebody writes to it" "$(count 11 5432) rows; $(inside -- cat /refused-mirror </dev/null)"
was=$(count 11 5432) && was_plain=$(count 11 5433); t=$(now); sleep 15; rows=$(count 11 5432) rows_plain=$(count 11 5433); took=$(($(now) - t))
note "Rows confirmed in a second, one after the other" "mirrored: $(((rows - was) * 1000 / took))$([ "$part" != power ] || echo ", on a plain disk beside it: $(((rows_plain - was_plain) * 1000 / took))")"
whole || give_up "The two disks are one while it writes" "$(ask a 'drbdadm cstate db; drbdadm dstate db')"
is "Nobody has had to go on alone so far" nobody "$(granted)"

takes_over() { # b goes on with its own disk, as soon as it has noticed and is allowed to
  limit=90 on b <<'E'
for _ in $(seq 200); do [ "$(drbdadm cstate db)" = Connected ] || break; sleep 0.1; done
echo "b sees: $(drbdadm cstate db), $(drbdadm dstate db)"
for _ in $(seq 40); do drbdadm primary db && break; sleep 0.5; done
[ "$(drbdadm role db | cut -d/ -f1)" = Primary ] || exit 1
mkdir -p /srv/mirror; mount /dev/drbd0 /srv/mirror || exit 1
rm -f /srv/mirror/data/postmaster.pid
systemd-run -q --unit=db-mirror -p User=postgres /usr/lib/postgresql/16/bin/postgres -D /srv/mirror/data
E
}
answers() { [ "$(limit=8 sql 12 5432 'insert into kept values (-1) on conflict (n) do update set n = -1 returning n')" = -1 ]; }
missing() { # file of confirmed numbers, address, port, table: how many of them are not there, of how many
  inside -- sh -c "cut -d' ' -f1 $1 | grep . | sort > /noted
    psql 'host=10.64.8.$2 port=$3 user=postgres connect_timeout=5' -qAtc 'select n from $4' > /there || { echo unknown; exit; }
    sort /there > /sorted; echo \$(comm -23 /noted /sorted | wc -l) of \$(wc -l < /noted)" </dev/null | tr -d '\r'
}
kept() { # what, then as for missing
  local found; found=$(missing "${@:2}")
  if [ "${found%% *}" = 0 ] && [ "${found##* }" -gt 20 ]; then pass "$1" "missing: $found"; else fail "$1" "missing: $found"; fi
}

if [ "$part" = power ]; then
  say "worker-1 loses its power"
  sudo pkill -KILL -f '^qemu-system-x86_64 -name worker-1'; t=$(now)
  ! pgrep -f '^qemu-system-x86_64 -name worker-1' >/dev/null || give_up "The server is dead" "it is not"
  takes_over || give_up "b goes on with its own disk" "it does not"
  within 60 answers || give_up "The database takes writes again" "it does not"
  pass "The database takes writes again, on the other server" "after $((($(now) - t) / 1000)) s"
  is "Who was allowed to" b "$(granted)"
  sleep 3; kept "Every confirmed row is there" /confirmed-mirror 12 5432 kept
  say "the plain disk, which only the dead server had"
  note "Its rows that were confirmed" "$(lines /confirmed-plain)"
  if out=$(timeout 20 vx machine plug "${m[b]}" block plain "$plain" 2>&1); then note "virtax gives it to b" "yes"; else note "virtax gives it to b" "no: $out"; fi
  if copy=$(timeout 30 vx disk copy "$plain" --name plain-copy --json 2>/tmp/why | id) && [ -n "$copy" ] && timeout 40 vx disk wait "$copy" >/tmp/why 2>&1 && timeout 20 vx machine plug "${m[b]}" block copy "$copy" >/tmp/why 2>&1; then
    on b <<'E'
for _ in $(seq 50); do [ -e /dev/disk/by-id/virtio-copy ] && break; sleep 0.2; done
mkdir -p /srv/plain; mount /dev/disk/by-id/virtio-copy /srv/plain && rm -f /srv/plain/data/postmaster.pid
systemd-run -q --unit=db-plain -p User=postgres /usr/lib/postgresql/16/bin/postgres -D /srv/plain/data
for _ in $(seq 40); do /usr/lib/postgresql/16/bin/pg_isready -q -h 127.0.0.1 -p 5433 && break; sleep 0.5; done
E
    note "A copy of it, as the pool has it: confirmed rows missing" "$(missing /confirmed-plain 12 5433 kept)"
  else note "A copy of it" "none: $(tr '\n' ' ' < /tmp/why)"; fi
  finish; exit
fi

say "worker-1 is cut off from everybody but its disks"
wall() { local a; for a in 10 20; do sudo iptables "$1" INPUT -s 10.9.0.21 -d 10.9.0.$a -j DROP; sudo iptables "$1" OUTPUT -s 10.9.0.$a -d 10.9.0.21 -j DROP; done; }
cut=$(ask a 'date +%s'); wall -I; t=$(now)
takes_over || { wall -D; give_up "b goes on with its own disk" "it does not"; }
within 60 answers || { wall -D; give_up "The database takes writes again" "it does not"; }
pass "The database takes writes again, on the other server" "after $((($(now) - t) / 1000)) s"
left=$((40 - ($(now) - t) / 1000)); [ $left -le 0 ] || sleep $left
wall -D; lasted=$((($(now) - t) / 1000))
within 60 opens a || give_up "a is back" "it is not"
is "Who was allowed to" b "$(granted)"
alive=$(ask a "awk '\$1 > $cut + 5 && \$1 < $cut + $lasted' /root/alive | wc -l")
[ "${alive:-0}" -gt 20 ] && pass "a was alive all the time" "$alive ticks in the $lasted s" || fail "a was alive all the time" "${alive:-no} ticks in the $lasted s"
is "The database on a still tries to write" active "$(ask a 'systemctl is-active own')"
is "Rows that a confirmed by itself, later than 5 s after the cut" 0 "$(ask a "awk '\$2 > $cut + 5' /root/own | wc -l")"
inside -- sh -c 'ssh a cat /root/own > /own' </dev/null
kept "Every row that a confirmed is on b" /own 12 5432 own
kept "Every row that somebody else got confirmed is on b" /confirmed-mirror 12 5432 kept
note "What a says of itself" "$(ask a 'drbdadm cstate db; drbdadm role db; drbdadm dstate db' | tr '\n' ' ')"
say "a starts anew, and is the second disk from now on"
timeout 60 vx machine stop "${m[a]}" --force --wait >/dev/null; timeout 60 vx machine start "${m[a]}" --wait >/dev/null; t=$(now)
within 200 opens a || give_up "a starts again" "it does not"
ask a 'modprobe drbd; drbdadm up db' >/dev/null
# When the two met again both were in charge. DRBD does not let that be: it hangs up, and has to be told to call again.
# It is not told whose data to throw away. If it finds that both have gone on alone it refuses, and this fails.
note "What b says of a, until it is told to call again" "$(ask b 'drbdadm cstate db')"
ask b 'drbdadm connect db' >/dev/null
if within 60 whole b; then pass "a has caught up with b" "$(ask b 'drbdadm role db; drbdadm dstate db' | tr '\n' ' ')on $(vx machine get "${m[a]}" | awk '/Worker:/ { print $2; exit }')"; same "after a has caught up"; else fail "a has caught up with b" "$(ask b 'drbdadm cstate db; drbdadm dstate db' | tr '\n' ' ')"; fi
finish
