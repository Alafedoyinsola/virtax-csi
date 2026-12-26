#!/usr/bin/env bash
# A volume's life in Kubernetes: two k3s nodes that are virtax machines, and nothing between them but the driver.
set -Euo pipefail
. "$(dirname "$0")/../spike/lib.sh"
image=ghcr.io/alafedoyinsola/virtax-csi:v0.1.0
snapshotter=https://raw.githubusercontent.com/kubernetes-csi/external-snapshotter/v8.7.1
declare -A node
kube() { vx machine exec "${node[1]}" -- env KUBECONFIG=/etc/rancher/k3s/k3s.yaml kubectl "$@"; }
apply() { vx machine exec "${node[1]}" --input -- env KUBECONFIG=/etc/rancher/k3s/k3s.yaml kubectl apply -f - >/dev/null; }
give_up() {
  fail "$1" "$2"
  kube get pods,pvc,pv,volumeattachments,volumesnapshots -A -o wide
  kube get events -A --sort-by=.lastTimestamp | tail -25
  kube -n virtax-csi logs deploy/controller --all-containers --tail=25
  kube -n virtax-csi logs ds/node -c driver --tail=25
  finish; exit 1
}
ours() { vx disk list --json | jq '[.[] | select(.labels["csi.virtax.dev/cluster"] == "demo")] | length'; }

say "two nodes"
net=$(vx network create --name k8s --json | id)
base=$(vx disk from-image docker.io/rancher/k3s:v1.37.4-k3s1 --name k3s --json | id); vx disk wait "$base" >/dev/null
prepare='mount -t cgroup2 cgroup2 /sys/fs/cgroup; mount --make-rshared /; xtables-set-mode.sh -m legacy;'
secret=$(openssl rand -hex 16)
for n in 1 2; do
  disk=$(vx disk copy "$base" --name "node-$n-boot" --json | id); vx disk wait "$disk" >/dev/null
  if [ $n = 1 ]; then run="server --disable traefik,metrics-server,servicelb,local-storage --disable-helm-controller"
  else run="agent --server https://10.64.7.11:6443"; fi
  node[$n]=$(vx machine create "$disk" --name "node-$n" --label csi.virtax.dev/cluster=demo --cpus 2 --memory 3G --net "eth0=$net:10.64.7.1$n" \
    --wait --json --command /bin/sh --command -c -- "$prepare exec k3s $run --token $secret --node-name node-$n" | id)
done
t=$(now)
for n in 1 2; do within 120 kube wait --for=condition=Ready node/node-$n --timeout=5s || give_up "Two nodes" "node-$n is not Ready"; done
pass "Two k3s nodes" "$(($(now) - t)) ms"

say "the driver"
for n in 1 2; do docker save "$image" | vx machine exec "${node[$n]}" --input -- ctr -n k8s.io images import - >/dev/null & done; wait
for crd in volumesnapshotclasses volumesnapshotcontents volumesnapshots; do curl -fsSL "$snapshotter/client/config/crd/snapshot.storage.k8s.io_$crd.yaml"; echo; echo ---; done | apply
for part in rbac-snapshot-controller setup-snapshot-controller; do curl -fsSL "$snapshotter/deploy/kubernetes/snapshot-controller/$part.yaml"; echo; echo ---; done | sed 's/replicas: 2/replicas: 1/' | apply
apply < deploy/virtax-csi.yaml
apply <<Y
{ apiVersion: v1, kind: Secret, metadata: { name: virtax, namespace: virtax-csi }, stringData: { cluster: demo, token: $(cat .token) } }
---
{ apiVersion: snapshot.storage.k8s.io/v1, kind: VolumeSnapshotClass, metadata: { name: virtax }, driver: csi.virtax.dev, deletionPolicy: Delete }
Y
kube -n virtax-csi rollout status ds/node --timeout=120s >/dev/null || give_up "The driver starts" "the node half does not"
kube -n virtax-csi rollout status deploy/controller --timeout=120s >/dev/null || give_up "The driver starts" "the controller does not"
within 30 kube get csinode node-2 -o 'jsonpath={.spec.drivers[0].name}'
pass "The driver starts" "$(kube -n virtax-csi get pods --no-headers | awk '{print $1, $2}' | tr '\n' ' ')"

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
kube get secrets -A -o json | grep -q "$(printf %s "$VIRTAX_API_KEY" | base64 -w0)" && fail "virtax's key is not in Kubernetes" "it is" || pass "virtax's key is not in Kubernetes" "no Secret has it"
kube delete pod reader restored cloned --wait=true >/dev/null
kube delete volumesnapshot snap --wait=true >/dev/null
kube delete pvc data restored cloned --wait=true >/dev/null
none() { [ "$(ours)" = 0 ]; }
if within 60 none; then pass "No disk is left in virtax" 0; else fail "No disk is left in virtax" "$(ours) are: $(kube get pv,volumesnapshotcontents 2>&1)"; fi
finish
