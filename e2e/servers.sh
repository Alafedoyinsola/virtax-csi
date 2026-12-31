#!/usr/bin/env bash
# Failover between two virtax servers (scripts/install-two.sh): the database is on worker-1, everybody else on worker-0.
# usage: servers.sh kill     its machine dies, and it has to come back on the other server
#        servers.sh silent   its server says nothing, and nothing may be done, whatever Kubernetes and virtax are told
set -Euo pipefail
. "$(dirname "$0")/../spike/lib.sh"
patience=400 nodes=3 memory=2560M on=([1]=worker-0 [2]=worker-0 [3]=worker-1)
. "$(dirname "$0")/cluster.sh"
. "$(dirname "$0")/writing.sh"
server() { vx machine get "${node[$1]}" | awk '/Worker:/ { print $2; exit }'; }
at="$(server 1) $(server 2) $(server 3)"
[ "$at" = "worker-0 worker-0 worker-1" ] && pass "The nodes' servers" "$at" || give_up "The nodes' servers" "they are on $at"
volume=$(kube get pvc data-db-0 -o 'jsonpath={.spec.volumeName}'); disk=$(kube get pv "$volume" -o 'jsonpath={.spec.csi.volumeHandle}')
has() { vx machine get "${node[$1]}" --json | grep -q "$disk"; }
has 3 && pass "The volume is plugged into node-3" "$disk" || fail "The volume is plugged into node-3" "it is not"

sound() { # The pool of this test has to be one: errors of its own would make the rest worthless.
  local log="sudo journalctl --no-pager -u virtax-worker -u virtax-storage | grep -c '$1'"
  is "On both servers: '$1'" "0 0" "$(bash -c "$log") $(ssh ubuntu@10.9.0.21 "$log")"
}

if [ "$1" = kill ]; then
  survive "The machine is killed" 3 vx machine stop "${node[3]}" --force
  is "The database went to the other server" worker-0 "$(server "$(where | tr -dc 0-9)")"
  has 2 && ! has 3 && pass "So did its volume" ok || fail "So did its volume" "it did not"
  back 3
  sound "the pool failed"; finish; exit
fi

monitor() { echo "$1" | sudo socat - UNIX:/run/worker-1.monitor >/dev/null; }
silent() { vx node list --json | jq -e '.members[] | select(.name == "worker-1" and .health == "dead")'; }
not_ready() { [ "$(kube get node node-3 -o 'jsonpath={.status.conditions[?(@.type=="Ready")].status}')" != True ]; }
phases() { vx machine get "${node[3]}" --json | jq -r '"\(.phase), wanted \(.wanted)"'; }
pod() { kube get pod db-0 -o 'jsonpath={.metadata.uid} on {.spec.nodeName}, restarts: {.status.containerStatuses[0].restartCount}'; }
left_alone() { # what, for how many seconds: looks again and again that nobody has touched the node, the pod or the volume
  local end=$(($(now) + $2 * 1000)) looks=0 bad="" taints at
  while [ "$(now)" -lt "$end" ]; do
    taints=$(kube get node node-3 -o 'jsonpath={.metadata.name} {.spec.taints[*].key}'); at=$(where)
    [[ $taints = node-3* ]] || { sleep 1; continue; } # Kubernetes did not answer: this look does not count
    [[ $taints != *out-of-service* ]] || bad+="the node is given up; "
    [ "$at" = node-3 ] || bad+="the pod is on '$at'; "
    has 3 || bad+="the volume is unplugged; "; ! has 1 || bad+="node-1 has the volume; "; ! has 2 || bad+="node-2 has the volume; "
    [ -z "$bad" ] || break
    looks=$((looks + 1)); sleep 2
  done
  if [ -z "$bad" ] && [ $looks -ge 10 ]; then pass "$1: nothing is touched" "for $2 s, in $looks looks"; else fail "$1: nothing is touched" "after $looks looks: $bad"; fi
}

say "worker-1 is cut off from everybody but its disks"
# This writes on, unseen: if the volume were given to another node now, two would write to it.
kube exec db-0 -- psql -U postgres -qc 'create table ticks (at timestamptz primary key default clock_timestamp())'
kube exec db-0 -- sh -c 'nohup sh -c "while :; do psql -U postgres -qc \"insert into ticks default values\"; sleep 0.5; done" >/dev/null 2>&1 &'
reached() { kube exec db-0 -- true; } # Kubernetes' way into the pod comes back a little after the node does.
was=$(pod); rows=$(written); start=$(kube exec db-0 -- psql -U postgres -Atc 'select clock_timestamp()' | tr -d '\r'); t=$(now)
wall() { local a; for a in 10 20; do sudo iptables "$1" INPUT -s 10.9.0.21 -d 10.9.0.$a -j DROP; sudo iptables "$1" OUTPUT -s 10.9.0.$a -d 10.9.0.21 -j DROP; done; }
wall -I
within 90 silent && pass "virtax calls the server dead" "after $((($(now) - t) / 1000)) s" || fail "virtax calls the server dead" "it does not"
within 90 not_ready && pass "Kubernetes calls the node not ready" "after $((($(now) - t) / 1000)) s" || fail "Kubernetes calls the node not ready" "it does not"
note "What virtax says of the machine" "$(phases)"
left_alone "Cut off" 60
[ "$(written)" -le $((rows + 200)) ] || fail "Nobody could reach the database" "somebody wrote to it"
wall -D; cut=$((($(now) - t) / 1000))
if within 120 beyond $(($(written) + 100)); then pass "Together again, the database answers" "it was cut off for $cut s"; else why 2>&1; give_up "Together again, the database answers" "it does not"; fi
is "It is the same pod, and was never restarted" "$was" "$(pod)"
within 60 reached || fail "Kubernetes reaches into the pod again" "it does not"
ticks=$(kube exec db-0 -- psql -U postgres -Atc "select count(*) from ticks where at > timestamptz '$start' + interval '10 s' and at < timestamptz '$start' + interval '$((cut - 5)) s'" | tr -d '\r')
[ "${ticks:-0}" -gt 20 ] && pass "It wrote all the time while nobody saw it" "$ticks rows" || fail "It wrote all the time while nobody saw it" "${ticks:-?} rows"
intact "Cut off"
sound "the pool failed"

say "worker-1 is frozen, and somebody stops the machine"
kube exec db-0 -- sync || fail "The database's files are flushed" "they are not"
monitor stop; within 90 silent || fail "virtax calls the frozen server dead" "it does not"
timeout 20 vx machine stop "${node[3]}" --force >/dev/null 2>&1; sleep 1
is "virtax does not take the wish for the deed" "running, wanted stopped" "$(phases)"
left_alone "Frozen" 40
# Until virtax has carried out the wish, the machine runs again, and its database may well take rows. Only then is it to move.
halted() { [ "$(phases)" = "stopped, wanted stopped" ]; }
before=$(written); monitor cont; t=$(now)
if within 240 halted; then pass "The server wakes, and virtax stops the machine" "$((($(now) - t) / 1000)) s after waking"; else give_up "The server wakes, and virtax stops the machine" "after 240 s it is '$(phases)', and the pod is on $(where)"; fi
t=$(now); rows=$(written); note "Rows it took between waking and the stop" "$((rows - before))"
if within 120 beyond $((rows + 20)); then pass "The database comes back" "$((($(now) - t) / 1000)) s after the stop, on $(where)"; else why 2>&1; give_up "The database comes back" "it does not"; fi
is "It is on the other server" node-2 "$(where)"
has 2 && ! has 3 && pass "So is its volume" ok || fail "So is its volume" "it is not"
intact "Frozen and stopped"
kube get events --field-selector reason=MachineStopped --no-headers | tail -1
# The target gives up a frozen server's connections, so by now the pool may have failed there. It may not have refused anything.
sound "target refused the command"
ssh ubuntu@10.9.0.21 'sudo journalctl --no-pager -u virtax-worker -u virtax-storage | grep "the pool failed"' | cut -c1-300
finish
