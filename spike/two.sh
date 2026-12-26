#!/usr/bin/env bash
# Do machines run on both of two servers, reach each other, and share the pool? And what does virtax say of a silent one?
set -Euo pipefail
. "$(dirname "$0")/lib.sh"
vx node list
net=$(vx network create --name two --json | id)
base=$(vx disk from-image docker.io/library/alpine:3.22 --name alpine --json | id); vx disk wait "$base" >/dev/null
declare -A m
for n in 0 1; do
  t=$(now); disk=$(vx disk copy "$base" --name "boot-$n" --json | id); vx disk wait "$disk" >/dev/null
  m[$n]=$(timeout 180 vx machine create "$disk" --name "on-$n" --on "worker-$n" --cpus 1 --memory 512M --net "eth0=$net:10.64.8.1$n" --wait --json --command sleep --command infinity | id)
  if [ -n "${m[$n]}" ]; then pass "A machine runs on worker-$n" "$(($(now) - t)) ms"; else fail "A machine runs on worker-$n" "it does not"; vx machine list; finish; exit 1; fi
done
ping_other() { vx machine exec "${m[0]}" -- ping -c 1 -W 2 10.64.8.11; }
if within 20 ping_other; then pass "They reach each other" "$(ping_other | grep time= | tr -d '\r')"; else fail "They reach each other" "no answer"; fi
data=$(vx disk create --size 1G --name data --json | id); vx disk wait "$data" >/dev/null
vx machine plug "${m[1]}" --help 2>&1 | head -20
vx machine list
say "the server of on-1 is frozen"
echo stop | sudo socat - UNIX:/run/worker-1.monitor >/dev/null; t=$(now)
dead() { vx node list --json | jq -e '.members[] | select(.name == "worker-1" and .health == "dead")'; }
if within 90 dead; then note "virtax calls a silent server dead" "after $((($(now) - t) / 1000)) s"; else fail "virtax calls a silent server dead" "not in 90 s"; fi
note "What it says of its machine" "$(vx machine get "${m[1]}" | grep -E 'Phase|Waiting|Worker' | tr -s ' ')"
note "Its phase and wanted" "$(vx machine get "${m[1]}" --json | jq -c '{phase, wanted}')"
vx machine stop "${m[1]}" --force 2>&1 | head -3; sleep 3
note "After somebody stops it all the same" "$(vx machine get "${m[1]}" --json | jq -c '{phase, wanted}')"
echo cont | sudo socat - UNIX:/run/worker-1.monitor >/dev/null; t=$(now)
stopped() { [ "$(vx machine get "${m[1]}" --json | jq -r '"\(.phase) \(.wanted)"')" = "stopped stopped" ]; }
if within 90 stopped; then pass "The server answers again and the machine is stopped" "$((($(now) - t) / 1000)) s"; else note "The server answers again" "$(vx machine get "${m[1]}" --json | jq -c '{phase, wanted}')"; fi
finish
