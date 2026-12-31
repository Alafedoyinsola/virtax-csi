# Sourced by the Kubernetes tests, with nodes and memory set, and in "on" the workers for some of them: k3s nodes that are virtax machines, and the driver on them.
# A test that makes a node itself has a function for it, node_2 say, and then one for each of these: load, more.
image=${image:-ghcr.io/alafedoyinsola/virtax-csi:v0.2.0}
snapshotter=https://raw.githubusercontent.com/kubernetes-csi/external-snapshotter/v8.7.1
declare -A node
declare -p on >/dev/null 2>&1 || on=()
patience=${patience:-120} # seconds, for each step of the setup
fetch() { curl -fsSL --retry 6 --retry-all-errors --retry-delay 2 "$@"; }
kube() { vx machine exec "${node[1]}" -- env KUBECONFIG=/etc/rancher/k3s/k3s.yaml kubectl "$@"; }
apply() { vx machine exec "${node[1]}" --input -- env KUBECONFIG=/etc/rancher/k3s/k3s.yaml kubectl apply -f - >/dev/null; }
give_up() {
  fail "$1" "$2"
  kube get pods,pvc,pv,volumeattachments,volumesnapshots -A -o wide
  kube get events -A --sort-by=.lastTimestamp | tail -25
  kube -n virtax-csi logs -l app=virtax-csi-controller --all-containers --prefix --tail=20
  kube -n virtax-csi logs ds/node -c driver --tail=25
  local n; for n in "${!node[@]}"; do
    echo "-- the console of node-$n, $(timeout 20 vx machine get "${node[$n]}" | grep -E 'Phase|Worker' | tr -s ' \n' ' ')"
    timeout 20 vx machine logs "${node[$n]}" 2>&1 | tail -n 30 | cut -c1-300
  done
  ! declare -F more >/dev/null || more
  echo "-- how busy the servers are"; top -bn1 | head -14
  [ ! -S /run/worker-1.monitor ] || timeout 20 ssh -o ConnectTimeout=5 ubuntu@10.9.0.21 'top -bn1 | head -14'
  finish; exit 1
}
ours() { disks csi.virtax.dev/cluster=demo; }
declare -F load >/dev/null || load() { docker save "$image" | vx machine exec "${node[$1]}" --input -- ctr -n k8s.io images import -; }

say "$nodes nodes"
net=$(vx network create --name k8s --json | id)
base=$(vx disk from-image docker.io/rancher/k3s:v1.37.4-k3s1 --name k3s --json | id); vx disk wait "$base" >/dev/null
prepare='mount -t cgroup2 cgroup2 /sys/fs/cgroup; mount --make-rshared /; xtables-set-mode.sh -m legacy;'
secret=$(openssl rand -hex 16)
for n in $(seq "$nodes"); do
  ! declare -F "node_$n" >/dev/null || { "node_$n"; continue; }
  disk=$(vx disk copy "$base" --name "node-$n-boot" --json | id); vx disk wait "$disk" >/dev/null
  if [ $n = 1 ]; then run="server --disable traefik,metrics-server,servicelb,local-storage --disable-helm-controller"
  else run="agent --server https://10.64.7.11:6443"; fi
  node[$n]=$(vx machine create "$disk" --name "node-$n" ${on[$n]:+--on "${on[$n]}"} --label csi.virtax.dev/cluster=demo --cpus 2 --memory "$memory" --net "eth0=$net:10.64.7.1$n" \
    --wait --json --command /bin/sh --command -c -- "$prepare exec k3s $run --token $secret --node-name node-$n" | id)
done
t=$(now)
for n in $(seq "$nodes"); do within "$patience" kube wait --for=condition=Ready node/node-$n --timeout=5s || give_up "The nodes" "node-$n is not Ready"; done
pass "$nodes k3s nodes" "$(($(now) - t)) ms"

say "the driver"
loading=(); for n in $(seq "$nodes"); do load "$n" >/dev/null & loading+=($!); done; wait "${loading[@]}"
for crd in volumesnapshotclasses volumesnapshotcontents volumesnapshots; do fetch "$snapshotter/client/config/crd/snapshot.storage.k8s.io_$crd.yaml"; echo; echo ---; done | apply
for part in rbac-snapshot-controller setup-snapshot-controller; do fetch "$snapshotter/deploy/kubernetes/snapshot-controller/$part.yaml"; echo; echo ---; done | sed 's/replicas: 2/replicas: 1/' | apply
after=5s; [ -z "${ALONE:-}" ] || after=0s
sed "s/--failover-after=5s/--failover-after=$after/" "${manifest:-deploy/virtax-csi.yaml}" | apply
apply <<Y
{ apiVersion: v1, kind: Secret, metadata: { name: virtax, namespace: virtax-csi }, stringData: { cluster: demo, token: $(cat .token) } }
---
{ apiVersion: snapshot.storage.k8s.io/v1, kind: VolumeSnapshotClass, metadata: { name: virtax }, driver: csi.virtax.dev, deletionPolicy: Delete }
Y
kube get crd volumesnapshotclasses.snapshot.storage.k8s.io volumesnapshotcontents.snapshot.storage.k8s.io volumesnapshots.snapshot.storage.k8s.io >/dev/null || give_up "The snapshot definitions are there" "they are not"
kube -n virtax-csi rollout status ds/node --timeout="${patience}s" >/dev/null || give_up "The driver starts" "the node half does not"
kube -n virtax-csi rollout status deploy/controller --timeout="${patience}s" >/dev/null || give_up "The driver starts" "the controller does not"
within 30 kube get csinode "node-$nodes" -o 'jsonpath={.spec.drivers[0].name}'
pass "The driver starts" "$(kube -n virtax-csi get pods --no-headers | awk '{print $1, $2}' | tr '\n' ' ')"

