#!/usr/bin/env bash
# A node dies under a database that is being written to. How long until it answers again, and is anything lost?
# With ALONE=1 the driver's failover is off, to see what Kubernetes does alone.
set -Euo pipefail
. "$(dirname "$0")/../spike/lib.sh"
nodes=3 memory=2560M
. "$(dirname "$0")/cluster.sh"

. "$(dirname "$0")/writing.sh"

if [ -n "${ALONE:-}" ]; then
  say "the machine is killed, and Kubernetes is alone"
  before=$(written); t=$(now); vx machine stop "${node[3]}" --force >/dev/null
  if within 480 beyond $((before + 100)); then note "Kubernetes alone: the database answers again" "after about $((($(now) - t) / 1000)) s"
  else note "Kubernetes alone: the database answers again" "not within 480 s"; fi
  note "Its pod" "$(kube get pod db-0 -o wide --no-headers | tr -s ' ')"
  finish; exit
fi

survive "The machine is killed" 3 vx machine stop "${node[3]}" --force
back 3
crash() { vx machine exec "${node[2]}" -- sh -c 'echo 1 > /proc/sys/kernel/sysrq; echo c > /proc/sysrq-trigger'; }
note "The machine before its kernel crashes" "$(vx machine get "${node[2]}" | grep -E 'Phase')"
survive "Its kernel crashes" 2 crash
note "The machine after its kernel crashed" "$(vx machine get "${node[2]}" | grep -E 'Phase|Ended|Waiting' | tr -s ' ')"
finish
