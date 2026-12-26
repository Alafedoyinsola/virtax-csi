#!/usr/bin/env bash
# A volume's life in Kubernetes: two k3s nodes that are virtax machines, and nothing between them but the driver.
set -Euo pipefail
. "$(dirname "$0")/../spike/lib.sh"
nodes=2 memory=3G
. "$(dirname "$0")/cluster.sh"

claim() { # name size [kind source]
  local from=""
  [ -z "${3:-}" ] || from="dataSource: { kind: $3, name: $4$([ "$3" = VolumeSnapshot ] && echo ', apiGroup: snapshot.storage.k8s.io') },"
  apply <<Y
{ apiVersion: v1, kind: PersistentVolumeClaim, metadata: { name: $1 },
  spec: { storageClassName: virtax, accessModes: [ReadWriteOnce], $from resources: { requests: { storage: $2 } } } }
Y
}
pod() { # name claim node
  apply <<Y
{ apiVersion: v1, kind: Pod, metadata: { name: $1 }, spec: { terminationGracePeriodSeconds: 0, nodeSelector: { kubernetes.io/hostname: $3 },
  containers: [{ name: main, image: "docker.io/library/alpine:3.22", command: [sleep, "86400"], volumeMounts: [{ name: v, mountPath: /data }] }],
  volumes: [{ name: v, persistentVolumeClaim: { claimName: $2 } }] } }
Y
  kube wait --for=condition=Ready "pod/$1" --timeout=90s >/dev/null
}
in_pod() { local p=$1; shift; kube exec "$p" -- sh -c "$*" | tr -d '\r'; }

say "a volume"
t=$(now); claim data 1Gi; pod writer data node-1 || give_up "A pod gets a new volume" "it does not start"
pass "A pod gets a new volume" "$(($(now) - t)) ms from the claim to a running pod"
in_pod writer 'echo first > /data/f; sync'
is "Its file system is ext4 on a virtax disk" ext4 "$(in_pod writer "grep ' /data ' /proc/mounts | cut -d' ' -f3")"

say "grow it under the pod"
kube patch pvc data --type merge -p '{"spec":{"resources":{"requests":{"storage":"3Gi"}}}}' >/dev/null
big() { [ "$(in_pod writer "df -m /data | awk 'END { print (\$2 > 2800) }'")" = 1 ]; }
if within 90 big; then pass "It grows while the pod runs" "$(in_pod writer 'df -h /data | tail -1')"; else give_up "It grows while the pod runs" "$(in_pod writer 'df -h /data | tail -1')"; fi

say "snapshot, restore, clone"
apply <<'Y'
{ apiVersion: snapshot.storage.k8s.io/v1, kind: VolumeSnapshot, metadata: { name: snap }, spec: { volumeSnapshotClassName: virtax, source: { persistentVolumeClaimName: data } } }
Y
kube wait --for=jsonpath='{.status.readyToUse}'=true volumesnapshot/snap --timeout=60s >/dev/null || give_up "A snapshot of a volume in use" "not ready"
pass "A snapshot of a volume in use" ok
in_pod writer 'echo second > /data/f; sync'
claim restored 4Gi VolumeSnapshot snap; claim cloned 3Gi PersistentVolumeClaim data
pod restored restored node-2 || give_up "A volume from the snapshot" "its pod does not start"
is "A volume from the snapshot has the data of then" first "$(in_pod restored 'cat /data/f')"
is "It is larger than the snapshot, as asked" 1 "$(in_pod restored "df -m /data | awk 'END { print (\$2 > 3700) }'")"
pod cloned cloned node-2 || give_up "A clone" "its pod does not start"
is "A clone has the data of now" second "$(in_pod cloned 'cat /data/f')"

say "to the other node"
t=$(now); kube delete pod writer --wait=true >/dev/null; pod reader data node-2 || give_up "A volume moves to another node" "the pod does not start"
is "A volume moves to another node with its data" second "$(in_pod reader 'cat /data/f')"
note "How long the move took" "$(($(now) - t)) ms from deleting the pod to running on the other node"

say "clean up"
is "The disks of three volumes and a snapshot are counted" 4 "$(ours)"
kube get secrets -A -o json | grep -q "$(printf %s "$VIRTAX_API_KEY" | base64 -w0)" && fail "virtax's key is not in Kubernetes" "it is" || pass "virtax's key is not in Kubernetes" "no Secret has it"
kube delete pod reader restored cloned --wait=true >/dev/null
kube delete volumesnapshot snap --wait=true >/dev/null
kube delete pvc data restored cloned --wait=true >/dev/null
none() { [ "$(ours)" = 0 ]; }
if within 60 none; then pass "No disk is left in virtax" 0; else fail "No disk is left in virtax" "$(ours) are: $(kube get pv,volumesnapshotcontents 2>&1)"; fi
finish
