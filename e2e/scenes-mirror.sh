#!/usr/bin/env bash
# What the second part of the video shows: a whole server dies. It is recorded as it happens; e2e/mirror.sh sets it up.
set -uo pipefail
. e2e/show.sh

title="7. A whole server loses its power"
scene "$title"
tell "Nobody is left who knows what stopped. So a plain volume waits for a person."
tell "A ${bold}virtax-mirrored$off volume is on two servers, and a row is confirmed when both have it."; echo
run "vx machine list | grep -E 'NAME|node-'" 1.5
run "kubectl get mirrors -o custom-columns=USED-ON:.status.primary,HALVES:.spec.halves[*].node" 1.5
tell "worker-1, with the database, is a virtual machine on this runner. Now its power is cut."; echo
state() { # what Kubernetes says, in one go: rows, whether node-3 is ready, which half goes on alone, the pod's node, whether it is ready
  vx machine exec "${node[1]}" -- env KUBECONFIG=/etc/rancher/k3s/k3s.yaml sh -c '
    kubectl exec writer -- sh -c "wc -l < /acknowledged" 2>/dev/null || echo "?"
    kubectl get node node-3 -o "jsonpath={.status.conditions[?(@.type==\"Ready\")].status}"; echo
    kubectl get mirrors -o "jsonpath={.items[0].status.alone}"; echo
    kubectl get pod db-0 -o "jsonpath={.spec.nodeName} {.status.conditions[?(@.type==\"Ready\")].status}" 2>/dev/null || true; echo' | tr -d '\r'
}
[ "$(kubectl get pod db-0 -o 'jsonpath={.spec.nodeName}')" = node-3 ] || die "the database is not on node-3"
before=$(rows)
# Typed first, and run when the clock starts, not before.
type_out "sudo pkill -KILL -f '^qemu-system-x86_64 -name worker-1'"; sleep 1.5
t=$(now); sudo pkill -KILL -f '^qemu-system-x86_64 -name worker-1'
printf '\e[2J'
event 0 "${red}worker-1 has no power$off"
said_alone="" said_gone="" said_moved="" said_back="" shown=$before
while :; do
  { read -r rows; read -r there; read -r alone; read -r on ready; } < <(state)
  at=$(since "$t")
  [ -z "$said_alone" ] && [ "$alone" = node-2 ] && { said_alone=1; event "$at" "it is decided: node-2's half goes on, and only that"; }
  [ -z "$said_gone" ] && [ -n "$said_alone" ] && [ "$on" != node-3 ] && { said_gone=1; event "$at" "the old pod is deleted"; }
  [ -z "$said_moved" ] && [ "$on" = node-2 ] && { said_moved=1; event "$at" "a new one starts on node-2"; }
  [ -z "$said_back" ] && [ "$on" = node-2 ] && [ "$rows" != "?" ] && [ "$ready" = True ] && [ "$rows" -gt "$shown" ] && { said_back=$(now); event "$at" "${green}the database takes rows again, on node-2$off"; }
  [ "$rows" = "?" ] || shown=$rows
  board "$title" "since worker-1 lost its power" "$at" "Kubernetes says: node-3 is" "$([ "$there" = True ] && echo ready || echo not ready)" \
    "the half that goes on alone" "${alone:-not decided}" \
    "the database's pod" "${on:-none}, $([ "$ready" = True ] && echo ready || echo not ready)" "rows confirmed" "$shown"
  if [ -n "$said_back" ] && [ "$(($(now) - said_back))" -gt 2500 ]; then break; fi
  [ "$(($(now) - t))" -lt 120000 ] || die "the database did not come back"
done
sleep 3

scene "8. Is anything lost?"
nothing_lost "$before"
echo
tell "When the halves lose each other, all writes are held until one record in Kubernetes says"
tell "which one goes on. The other confirms nothing any more, even if it is alive and cut off."
tell "58 kills and network cuts and 10 failed disks so far: no confirmed row was missing."
tell "This part is new, and experimental."
echo
tell "The official CSI test suite passes on real virtax. Tests, limits and how to install it:"
printf '\n  %sgithub.com/Alafedoyinsola/virtax-csi%s\n' "$bold$cyan" "$off"
sleep 3
