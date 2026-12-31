#!/usr/bin/env bash
# Mirrored volumes on two virtax servers (scripts/install-two.sh): a database on one, whose volume is on both. node-1 is
# Kubernetes itself and somebody who writes to the database. node-2, on the same server, and node-3, on the other, are
# machines with a system of their own, because virtax's kernel has no DRBD.
# usage: mirror.sh power  DIRECTORY   the database's server loses its power
#        mirror.sh cutoff DIRECTORY   it is cut off from everybody, and lives on. Then it comes back, and the other node dies
#        mirror.sh second DIRECTORY   the server that dies is the other one, which has only the second half
#        mirror.sh demo   DIRECTORY   records e2e/scenes-mirror.sh, the second part of the video, in which it loses its power
#        DIRECTORY is where scripts/mirror-image.sh has put the nodes' image and its key
set -Euo pipefail
. "$(dirname "$0")/../spike/lib.sh"
part=$1 dir=$2
patience=400 nodes=3 memory=2560M on=([1]=worker-0 [2]=worker-0 [3]=worker-1)

inside() { timeout "${limit:-60}" vx machine exec "$client" "$@"; }                    # a machine that has the key to the nodes
at() { inside --input -- ssh "node-$1" script "${@:2}"; }                               # a node: runs the script that comes in
ask() { inside -- ssh "node-$1" "$2" 2>/dev/null </dev/null | tr -d '\r'; }             # a node: the answer to one command
load() {
  if [ "$1" = 1 ]; then docker save "$image" | vx machine exec "${node[1]}" --input -- ctr -n k8s.io images import -
  else docker save "$image" | limit=200 inside --input -- ssh "node-$1" k3s ctr -n k8s.io images import -; fi
}
more() {
  echo "-- the mirrors"; kube get mirrors -o json | jq -c '.items[] | .spec, .status'
  kube -n virtax-csi logs -l app=virtax-csi-node -c driver --prefix --tail=60 | grep -v 'Feature gate'; kube get nodes -o json | jq -c '.items[] | [.metadata.name, .spec.taints, .status.volumesInUse]'
  local n; for n in 2 3; do
    echo "-- node-$n"; limit=20 ask $n "cat /proc/drbd /sys/module/drbd/parameters/usermode_helper; drbdsetup show; ls -l /var/lib/kubelet/plugins/csi.virtax.dev; dmesg | grep -iE 'drbd|error' | tail -n 90; journalctl --no-pager -u k3s-agent -n 25 | cut -c1-250"
  done
}

# The first of the two brings the image in, through that machine: virtax fetches a disk only from a public address.
image_in() {
  local boot to t; t=$(now)
  boot=$(vx disk from-image docker.io/library/postgres:17-alpine --name client --json | id); timeout 120 vx disk wait "$boot" >/dev/null
  client=$(timeout 120 vx machine create "$boot" --name client --on worker-0 --memory 512M --net "eth0=$net:10.64.7.5" --wait --json -- sleep 86400 | id)
  inside -- apk add -q openssh-client zstd coreutils util-linux >/dev/null || give_up "The machine with the key gets its tools" "it does not"
  system=$(vx disk create 6G --name system --json | id); vx disk wait "$system" >/dev/null
  vx machine plug "$client" block system "$system" >/dev/null; within 20 dev "$client" system; to=$(dev "$client" system)
  limit=300; zstd -q -1 -T0 -c "$dir/node.raw" | inside --input -- sh -c "blkdiscard -f -z $to && zstd -dcq | dd of=$to bs=4M iflag=fullblock conv=sparse,fsync 2>/dev/null" || give_up "The nodes' image is in" "it is not"; limit=60
  vx machine unplug "$client" system >/dev/null || give_up "The nodes' image is let go" "virtax refuses"
  within 20 gone "$client" system || give_up "The nodes' image is let go" "the machine still has it"
  inside --input -- sh -c 'mkdir -p /root/.ssh; cat > /root/.ssh/key; chmod 600 /root/.ssh/key' < "$dir/key"
  inside --input -- sh -c 'cat > /root/.ssh/config' <<'C'
Host node-2
  HostName 10.64.7.12
Host node-3
  HostName 10.64.7.13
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
C
  # Its server first writes the rest of it to the pool, and until then it can be neither copied nor plugged in elsewhere.
  for n in 2 3; do within 150 copies $n || { vx disk get "$system"; vx machine get "$client"; give_up "The disks to start from" "$(cat /tmp/why)"; }; done
  note "The nodes' image is in" "$((($(now) - t) / 1000)) s"
}
copies() { local d; d=$(vx disk copy "$system" --name "node-$1-boot" --json 2>/tmp/why | id) && [[ $d = dsk_* ]] && echo "$d" > "/tmp/node-$1-boot"; }
opens() { [ "$(limit=10 ask "$1" 'echo in')" = in ]; }
own_node() {
  local n=$1 boot; boot=$(cat "/tmp/node-$n-boot"); vx disk wait "$boot" >/dev/null
  node[$n]=$(timeout 180 vx machine create "$boot" --kind efi --name "node-$n" --on "${on[$n]}" --label csi.virtax.dev/cluster=demo --cpus 2 --memory 2G --net "eth0=$net:10.64.7.1$n" --wait --json | id)
}
join() {
  within 300 opens "$1" || give_up "node-$1 starts" "it does not let us in"
  at "$1" "node-$1" "$secret" <<'J' || give_up "node-$1 joins" "it does not"
set -e
hostnamectl set-hostname "$1"; mkdir -p /etc/rancher/k3s
printf 'server: https://10.64.7.11:6443\ntoken: %s\nnode-name: %s\n' "$2" "$1" > /etc/rancher/k3s/config.yaml
systemctl start --no-block k3s-agent; grep -m1 version /proc/drbd
J
}
node_2() { image_in; own_node 2; own_node 3; join 2; join 3; }
node_3() { :; }

. "$(dirname "$0")/cluster.sh"
database=/tmp/database.yaml; sed 's/storageClassName: virtax,/storageClassName: virtax-mirrored,/; s/storage: 2Gi/storage: 1Gi/' e2e/database.yaml > $database
grep -q virtax-mirrored $database || give_up "The database asks for a mirrored volume" "it does not"
[ "$part" != second ] || sed -i 's/values: \[node-3\]/values: [node-2]/' $database
. "$(dirname "$0")/writing.sh"

server() { vx machine get "${node[$1]}" | awk '/Worker:/ { print $2; exit }'; }
is "The nodes' servers" "worker-0 worker-0 worker-1" "$(server 1) $(server 2) $(server 3)"
status() { kube get mirrors -o json | jq -r ".items[0] | $1"; }
alone() { status '.status.alone // "nobody"'; }
whole() { [ "$(alone)" = nobody ] && [ "$(status '[.status.halves[].state | select(startswith("Connected") and endswith("UpToDate/UpToDate"))] | length')" = 2 ]; }
is "Its two halves" "node-2 node-3" "$(status '[.spec.halves[].node] | sort | join(" ")')"
is "The disks of the driver" 2 "$(ours)"
within 20 whole && pass "Both halves have everything" "$(status '.status.halves | to_entries | map("\(.key): \(.value.state)") | join("; ")')" || give_up "Both halves have everything" "they do not"
kube get mirrors
is "kubectl get mirrors shows both" "node-2 node-3" "$(kube get mirrors --no-headers | awk '{ print $(NF - 2); print $(NF - 1) }' | sort | xargs)"
rate() { local a b; a=$(written); sleep 10; b=$(written); echo $(((b - a) / 10)); }
note "Rows confirmed in a second, each with a connection of its own" "$(rate)"

complaints='I/O error|WARNING: CPU|BUG:|EXT4-fs error|local WRITE IO error'
# Without the one known warning. When DRBD goes on without the other half, its w_after_conn_state_ch writes to the disk
# under rcu_read_lock, in Linux 6.8 and in the newest. With CONFIG_PREEMPT_RCU, which Ubuntu has, the lock holds meanwhile.
unknown() {
  awk '/cut here/ { block = ""; inside = 1 } !inside { print; next } { block = block $0 "\n" }
    /end trace/ { inside = 0; if (block !~ /rcu_note_context_switch/ || block !~ /drbd_uuid_new_current/ || block !~ /w_after_conn_state_ch/) printf "%s", block }
    END { if (inside) printf "%s", block }' "$1"
}
kernel() { # node: errors that nobody asks for would make the rest worthless
  local found; ask "$1" dmesg > "results/dmesg-$part-node-$1.txt"
  [ -s "results/dmesg-$part-node-$1.txt" ] || { fail "The kernel of node-$1 has no complaints" "it cannot be asked"; return; }
  found=$(unknown "results/dmesg-$part-node-$1.txt" | grep -E "$complaints")
  grep -q 'rcu_note_context_switch' "results/dmesg-$part-node-$1.txt" && note "The kernel of node-$1 warns of a sleep under a lock" "known, from DRBD itself; any other counts as a complaint"
  [ -z "$found" ] && pass "The kernel of node-$1 has no complaints" ok || { fail "The kernel of node-$1 has no complaints" "$(wc -l <<<"$found"), the first: $(head -n 1 <<<"$found")"; grep -B3 -A40 'cut here' "results/dmesg-$part-node-$1.txt" | head -n 120; }
}
tainted() { kube get node "node-$1" -o 'jsonpath={.spec.taints[*].key}' | grep -q csi.virtax.dev/out-of-date; }
in_use_nowhere_else() { is "$1: who has everything" "$2" "$(alone)"; is "$1: the volume is in use on" "$2" "$(status .status.primary)"; }
healed() { whole && ! tainted "$1"; }
recent() { # DRBD copies again, after a hard stop, all that was written to lately: up to 1237 areas of 4 MiB
  note "$1: areas of 4 MiB that were written to lately, of 257: see changed" "$(ask 2 'p=/sys/module/drbd/parameters/proc_details; echo 1 > $p; grep -o "act_log: .*" /proc/drbd; echo 0 > $p')"
}
marked() { note "What the driver says was marked for that reason" "$(kube -n virtax-csi logs -l app=virtax-csi-node -c driver --tail=-1 | grep -o 'Marked additional.*' | tr '\n' ';')"; }
speed() { note "How fast it was copied" "$(ask "$1" "dmesg | grep -oE 'will sync [0-9]+ KB|Resync done .*' | tail -n 2 | tr '\n' ' '")"; }
same() { # when: DRBD compares every block of the one with the other's
  local n differ compared; n=$(status .spec.number)
  ask 2 "drbdsetup verify $n" >/dev/null; sleep 2
  verified() { ask 2 "sed -n '/^ *$n:/p' /proc/drbd" | grep -q cs:Connected; }
  within 120 verified || { fail "The halves are the same, block for block, $1" "they are still compared"; return; }
  differ=$(ask 2 "sed -nE '/^ *$n:/,/oos/s/.* oos:([0-9]+).*/\1/p' /proc/drbd"); compared=$(ask 2 "dmesg | grep -oE 'Online verify done.*' | tail -n 1")
  if [ "$differ" = 0 ] && [ -n "$compared" ]; then pass "The halves are the same, block for block, $1" "$compared"; else fail "The halves are the same, block for block, $1" "KiB that differ: '$differ'; $compared"; fi
}
power_off() { sudo pkill -KILL -f '^qemu-system-x86_64 -name worker-1'; ! pgrep -f '^qemu-system-x86_64 -name worker-1'; }

if [ "$part" = demo ]; then
  declare -p node > .nodes
  python3 e2e/record.py results/mirror.cast bash e2e/scenes-mirror.sh || fail "The scenes" "one of them failed"
  in_use_nowhere_else "Afterwards" node-2; intact "Afterwards"; kernel 2
  finish; exit
fi

if [ "$part" = power ]; then
  survive "The server loses its power" 3 power_off
  in_use_nowhere_else "Afterwards" node-2
  within 20 tainted 3 && pass "No new pod goes to the node with the old half" ok || fail "No new pod goes to the node with the old half" "it has no taint"
  sleep 10; intact "Ten seconds later"; kernel 2
  finish; exit
fi

if [ "$part" = second ]; then
  is "The database is on" node-2 "$(where)"
  pod() { kube get pod db-0 -o 'jsonpath={.metadata.uid} on {.spec.nodeName}, restarts: {.status.containerStatuses[0].restartCount}'; }
  say "the disk under the database fails"
  recent "Where the file system was made"
  # As DRBD does by itself when a write is refused: it lets go of the disk, and works through the other half.
  was=$(pod) before=$(written) t=$(now); ask 2 "drbdsetup detach $(status .spec.number) --force && echo yes" | grep -q yes || give_up "Its disk is taken away" "it is not"
  copied() { ask 2 dmesg | awk '/Failed -> Diskless/ { gone = 1 } gone && /Resync done/ { back = 1 } END { exit !back }'; }
  mended() { copied && healed 2; }
  within 180 mended && pass "It has its disk again, with everything" "after $((($(now) - t) / 1000)) s" || give_up "It has its disk again, with everything" "it has not"
  within 30 beyond $((before + 50)) && pass "The database went on" "$(($(written) - before)) rows since" || give_up "The database went on" "it did not"
  is "The pod was never restarted" "$was" "$(pod)"
  speed 2; marked; same "after its disk failed"; intact "After its disk failed"

  say "the server with the second half loses its power"
  was=$(pod) before=$(written); power_off || give_up "The server is dead" "it is not"
  within 60 beyond $((before + 100)) || { why 2>&1; give_up "The database goes on" "it does not, after 60 s"; }
  gap=$(kube exec writer -- awk -v from="$before" 'NR > from && $2 - last > most { most = $2 - last } { last = $2 } END { printf "%.1f", most }' /acknowledged)
  pass "The database goes on" "the longest it kept anybody waiting was $gap s"
  is "It is the same pod, and was never restarted" "$was" "$(pod)"
  in_use_nowhere_else "Afterwards" node-2
  say "the database is started again, with one half"
  before=$(written); kube delete pod db-0 --wait=false >/dev/null
  within 90 beyond $((before + 100)) && pass "It starts with one half" "on $(where)" || { why 2>&1; give_up "It starts with one half" "it does not"; }
  intact "With one half"; kernel 2
  finish; exit
fi

say "the database's server is cut off from everybody but its disks"
# Writes to the database from its own node, where nobody has to be reached for it, and notes when each row was confirmed.
kube exec db-0 -- psql -U postgres -qc 'create table own (n int primary key)'
at 3 "$(kube get pod db-0 -o 'jsonpath={.status.podIP}')" <<'W'
printf '%s\n' '#!/bin/bash' "seq 1 5000000 | sed 's/.*/insert into own values (&) returning n;/' | PGPASSWORD=test stdbuf -oL psql -h $1 -U postgres -qAt -v ON_ERROR_STOP=1 | while read -r n; do echo \$n \$EPOCHSECONDS; done > /root/own" > /root/own.sh
systemd-run -q --unit=own bash /root/own.sh
systemd-run -q --unit=alive bash -c 'while :; do echo $EPOCHSECONDS; sleep 1; done > /root/alive'
W
rows_of_its_own() { [ "$(ask 3 'wc -l < /root/own')" -gt 50 ]; }
within 30 rows_of_its_own || give_up "Its own node writes to it" "$(ask 3 'cat /root/own | tail -n 3; systemctl status own | tail -n 5')"
wall() { local a; for a in 10 20; do sudo iptables "$1" INPUT -s 10.9.0.21 -d 10.9.0.$a -j DROP; sudo iptables "$1" OUTPUT -s 10.9.0.$a -d 10.9.0.21 -j DROP; done; }
cut=$(ask 3 'echo $EPOCHSECONDS'); t=$(now)
survive "The server is cut off" 3 wall -I
in_use_nowhere_else "Cut off" node-2
left=$((45 - ($(now) - t) / 1000)); [ $left -le 0 ] || sleep $left
wall -D; lasted=$((($(now) - t) / 1000)); t=$(now)
within 60 opens 3 || give_up "The server is back" "it is not"
alive=$(ask 3 "awk '\$1 > $cut + 7 && \$1 < $cut + $lasted' /root/alive | wc -l")
[ "${alive:-0}" -gt 20 ] && pass "Its node was alive all the time" "$alive ticks in the $lasted s" || fail "Its node was alive all the time" "${alive:-no} ticks in the $lasted s"
is "Rows that it confirmed by itself, later than 7 s after the cut" 0 "$(ask 3 "awk '\$2 > $cut + 7' /root/own | wc -l")"
inside -- sh -c 'ssh node-3 cat /root/own | cut -d" " -f1 | sort' </dev/null | tr -d '\r' > /tmp/own
kube exec db-0 -- psql -U postgres -qAtc 'select n from own' | tr -d '\r' | sort > /tmp/there
missing=$(comm -23 /tmp/own /tmp/there | wc -l)
[ "$missing" = 0 ] && [ "$(wc -l < /tmp/own)" -gt 50 ] && pass "Rows that its own node got confirmed, and that are missing" "0 of $(wc -l < /tmp/own)" || fail "Rows that its own node got confirmed, and that are missing" "$missing of $(wc -l < /tmp/own)"

say "the old half is brought up to date"
within 180 healed 3 && pass "Both halves have everything again, and pods may go to the node" "$((($(now) - t) / 1000)) s after the server was back" || give_up "Both halves have everything again" "they do not"
speed 3; marked; recent "Where it was only mounted"; same "after the cut"
intact "Both halves"; kernel 2

survive "The other node's machine is killed" 2 vx machine stop "${node[2]}" --force
in_use_nowhere_else "On the half that was old" node-3
vx machine start "${node[2]}" >/dev/null; t=$(now)
within 300 opens 2 || give_up "node-2 starts again" "it does not"
within 240 healed 2 && pass "node-2 is back, and both halves have everything" "$((($(now) - t) / 1000)) s after it was started" || give_up "node-2 is back, and both halves have everything" "they do not"
speed 2; same "after a node was away"; intact "At the end"

say "the volume is removed"
kube delete statefulset/db --wait --timeout=90s >/dev/null; kube delete pvc data-db-0 --wait=false >/dev/null
nothing() { [ "$(ours)" = 0 ] && [ -z "$(kube get mirrors,pv -o name)" ]; }
within 90 nothing && pass "Nothing is left of it" "no disk, no mirror" || give_up "Nothing is left of it" "$(ours) disks, $(kube get mirrors,pv -o name | tr '\n' ' ')"
is "Nor in the kernels" "0 0" "$(ask 2 'grep -c cs: /proc/drbd') $(ask 3 'grep -c cs: /proc/drbd')"
finish
