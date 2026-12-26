#!/usr/bin/env bash
# What the video shows. It is recorded as it happens; e2e/demo.sh sets it up.
set -uo pipefail
. spike/lib.sh >/dev/null
. ./.nodes
kubectl() { vx machine exec "${node[1]}" -- env KUBECONFIG=/etc/rancher/k3s/k3s.yaml kubectl "$@"; }
apply() { vx machine exec "${node[1]}" --input -- env KUBECONFIG=/etc/rancher/k3s/k3s.yaml kubectl apply -f -; }
bold=$'\e[1m' dim=$'\e[2m' green=$'\e[32m' red=$'\e[31m' yellow=$'\e[33m' cyan=$'\e[36m' off=$'\e[0m'
scene() { printf '\e[2J\e[H%s%s%s\n\n' "$bold$cyan" "$1" "$off"; }
tell() { printf '%s\n' "$1"; sleep "$(awk -v n="${#1}" 'BEGIN { print 0.8 + n * 0.045 }')"; }
type_out() { printf '%s$%s ' "$green" "$off"; local i; for ((i = 0; i < ${#1}; i++)); do printf %s "${1:i:1}"; sleep 0.015; done; }
run() { type_out "$1"; echo; eval "$1"; echo; sleep "${2:-1.5}"; } # types a command, and runs it
die() { echo "$red$1$off"; exit 1; }

scene "virtax-csi: Kubernetes volumes that are virtax disks"
tell "Kubernetes pods need volumes that outlive them, and that follow them to another node."
tell "This driver makes them from virtax disks, for clusters whose nodes are virtax machines."
tell "And when a node's machine dies, it brings its databases back in seconds."
echo
tell "${dim}A real run on a GitHub runner. Waits over 3 s are cut short, but never the clock.$off"

scene "1. The nodes are virtax machines"
run "vx machine list" 2.5
run "kubectl get nodes" 2.5

scene "2. A claim becomes a virtax disk"
claim='{ apiVersion: v1, kind: PersistentVolumeClaim, metadata: { name: data },
  spec: { storageClassName: virtax, accessModes: [ReadWriteOnce],
    resources: { requests: { storage: 1Gi } } } }'
pod='{ apiVersion: v1, kind: Pod, metadata: { name: app }, spec: { nodeSelector: { kubernetes.io/hostname: node-2 }, terminationGracePeriodSeconds: 0,
  containers: [{ name: app, image: "docker.io/library/alpine:3.22", command: [sleep, "9999"], volumeMounts: [{ name: v, mountPath: /data }] }],
  volumes: [{ name: v, persistentVolumeClaim: { claimName: data } }] } }'
tell "$dim$claim$off"; echo
run 'printf "%s\n---\n%s" "$claim" "$pod" | apply   # and a pod that uses it' 0
run 'kubectl wait --for=condition=Ready pod/app --timeout=90s' 0.5
run 'kubectl exec app -- df -h /data' 1.5
tell "The disk was plugged into the running machine, found by its serial number, and formatted."

scene "3. It grows under the running pod, and a snapshot keeps what was"
kubectl exec app -- sh -c 'echo "written before the snapshot" > /data/note; sync'
run "kubectl patch pvc data --type merge -p '{\"spec\":{\"resources\":{\"requests\":{\"storage\":\"3Gi\"}}}}'" 0
grown() { [ "$(kubectl exec app -- df -m /data | awk 'END { print ($2 > 2800) }')" = 1 ]; }
within 90 grown || die "it did not grow"
run 'kubectl exec app -- df -h /data' 1.5
snap='{ apiVersion: snapshot.storage.k8s.io/v1, kind: VolumeSnapshot, metadata: { name: snap }, spec: { volumeSnapshotClassName: virtax,
  source: { persistentVolumeClaimName: data } } }'
run 'echo "$snap" | apply' 0
run "kubectl wait --for=jsonpath='{.status.readyToUse}'=true volumesnapshot/snap --timeout=60s" 0.5
run 'kubectl get volumesnapshot snap -o custom-columns=READY:.status.readyToUse' 1.5
tell "A snapshot is a copy-on-write copy in virtax: it does not stop the pod."

scene "4. virtax's API key never enters Kubernetes"
tell "That key can do everything. So the driver has only a token, and talks to a broker"
tell "inside virtax, which keeps the key."
tell "The broker asks virtax which machine is calling,"
tell "and shows it this cluster's disks and nothing else."; echo
key=$(printf %s "$VIRTAX_API_KEY" | base64 -w0)
run 'kubectl get secrets -A -o json | grep -c "$key"   # how many Secrets have it' 2.5

scene "5. A node dies under a database"
tell "PostgreSQL runs on node-3. A client on node-1 inserts one row after the other,"
tell "and notes each one that the database confirmed."; echo
run 'kubectl get pods -o custom-columns=POD:.metadata.name,NODE:.spec.nodeName,IS:.status.phase' 2.5
tell "Now the database's machine is killed, as if its power were cut."; echo
volume=$(kubectl get pvc data-db-0 -o 'jsonpath={.spec.volumeName}')
disk=$(kubectl get pv "$volume" -o 'jsonpath={.spec.csi.volumeHandle}')
state() { # what Kubernetes says, in one go: rows, the taint, the pod's node, whether it is ready
  vx machine exec "${node[1]}" -- env KUBECONFIG=/etc/rancher/k3s/k3s.yaml sh -c '
    kubectl exec writer -- sh -c "wc -l < /acknowledged" 2>/dev/null || echo "?"
    kubectl get node node-3 -o "jsonpath={.spec.taints[*].key}"; echo
    kubectl get pod db-0 -o "jsonpath={.spec.nodeName} {.status.conditions[?(@.type==\"Ready\")].status}" 2>/dev/null || true; echo' | tr -d '\r'
}
[ "$(kubectl get pod db-0 -o 'jsonpath={.spec.nodeName}')" = node-3 ] || die "the database is not on node-3"
log=() last=""
event() { log+=("$(printf '%5.1f s  %s' "$1" "$2")"); }
before=$(kubectl exec writer -- sh -c 'wc -l < /acknowledged' | tr -d '\r')
# Typed first, and run when the clock starts, not before.
type_out "vx machine stop ${node[3]} --force"; sleep 1.5
t=$(now); vx machine stop "${node[3]}" --force >/dev/null 2>&1 &
printf '\e[2J'
event 0 "${red}node-3's machine is killed$off"
said_stopped="" said_unplugged="" said_taint="" said_moved="" said_back="" shown=0
while :; do
  { read -r rows; read -r taints; read -r on ready; } < <(state)
  phase=$(vx machine get "${node[3]}" | awk '/Phase:/ { $1 = ""; print; exit }')
  holder=nobody
  vx machine get "${node[3]}" --json | grep -q "$disk" && holder=node-3
  vx machine get "${node[2]}" --json | grep -q "$disk" && holder=node-2
  at=$(awk -v ms="$(($(now) - t))" 'BEGIN { print ms / 1000 }')
  [ -z "$said_stopped" ] && [ "$phase" = " stopped" ] && { said_stopped=1; event "$at" "virtax: the machine is stopped"; }
  [ -z "$said_unplugged" ] && [ "$holder" != node-3 ] && { said_unplugged=1; event "$at" "the volume is unplugged from it"; }
  [ -z "$said_taint" ] && [[ $taints = *out-of-service* ]] && { said_taint=1; event "$at" "Kubernetes is told: out of service"; }
  [ -z "$said_moved" ] && [ "$holder" = node-2 ] && { said_moved=1; event "$at" "the volume is plugged into node-2"; }
  [ -z "$said_back" ] && [ "$on" = node-2 ] && [ "$rows" != "?" ] && [ "$ready" = True ] && [ "$rows" -gt "$((shown + 0))" ] && [ "$shown" -gt 0 ] && { said_back=$at; event "$at" "${green}the database takes rows again, on node-2$off"; }
  [ "$rows" = "?" ] || shown=$rows
  printf '\e[H%s5. A node dies under a database%s\e[K\n\e[K\n' "$bold$cyan" "$off"
  printf '  %-28s %s%6.1f s%s\e[K\n\e[K\n' "since the machine was killed" "$bold$yellow" "$at" "$off"
  printf '  %-28s %s\e[K\n' "node-3's machine" "${phase# }" "the volume is plugged into" "$holder" "the database's pod" "${on:-none}, $([ "$ready" = True ] && echo ready || echo not ready)" "rows confirmed" "$shown"
  printf '\e[K\n'; printf '  %s\e[K\n' "${log[@]}"; printf '\e[J'
  if [ -n "$said_back" ] && [ "$shown" -gt $((before + 100)) ]; then break; fi
  [ "$(($(now) - t))" -lt 120000 ] || die "the database did not come back"
done
sleep 4

scene "6. Is anything lost?"
tell "Every row that the client noted is looked for in the database, on its new node."; echo
cat > /tmp/compare <<'S'
cut -d" " -f1 /acknowledged | sort > /noted
for try in 1 2 3 4 5; do
  if PGCONNECT_TIMEOUT=5 psql -h "$DB_SERVICE_HOST" -U postgres -qAtc "select n from t" > /there; then
    sort /there > /sorted; echo "confirmed: $(wc -l < /noted)   missing: $(comm -23 /noted /sorted | wc -l)"; exit
  fi; sleep 1
done; echo "the table cannot be read"; exit 1
S
compare=$(cat /tmp/compare)
run 'kubectl exec writer -- sh -c "$compare" | tee /tmp/compared' 2
grep -q "missing: 0" /tmp/compared || die "rows are missing, or could not be read"
gap=$(kubectl exec writer -- awk -v from="$before" 'NR > from && $2 - last > most { most = $2 - last } { last = $2 } END { printf "%.1f", most }' /acknowledged)
tell "The client was without its database for ${bold}$gap seconds$off."
echo
tell "The same kill with failover off: Kubernetes had not recovered after 480 seconds."
tell "It cannot tell a dead node from one that is cut off, so it waits for a person."

scene "7. Why this is safe"
tell "virtax knows which machines are stopped, and the driver goes by nothing less:"
tell "  - the volume is unplugged first, so the old machine could not write even if it came back"
tell "  - only then is Kubernetes told to start the pod elsewhere"
tell "  - if a whole virtax server goes silent, it does nothing: its machines may still run"
echo
tell "The official CSI test suite passes on real virtax. Tests, limits and how to install it:"
printf '\n  %sgithub.com/Alafedoyinsola/virtax-csi%s\n' "$bold$cyan" "$off"
sleep 4
