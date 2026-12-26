#!/usr/bin/env bash
# Can a pod, as a CSI node plugin would, mount a virtax disk for another pod on a k3s node that is a virtax machine?
set -Euo pipefail
. "$(dirname "$0")/lib.sh"
kube() { vx machine exec "$node" -- env KUBECONFIG=/etc/rancher/k3s/k3s.yaml kubectl "$@"; }
apply() { vx machine exec "$node" --input -- env KUBECONFIG=/etc/rancher/k3s/k3s.yaml kubectl apply -f -; }
give_up() { fail "$1" "$2"; kube get pods -A -o wide; kube get events -A | tail -20; vx machine logs "$node" --tail 60; finish; exit 1; }

say "a k3s node"
net=$(vx network create --name k3s --json | id)
base=$(vx disk from-image docker.io/rancher/k3s:v1.37.4-k3s1 --name k3s --json | id); vx disk wait "$base" >/dev/null
t=$(now)
# The guest's kernel lacks an nf_tables expression that k3s' policy rules use, hence the legacy iptables.
node=$(vx machine create "$base" --name node-1 --cpus 2 --memory 3G --net "eth0=$net" --wait --json --command /bin/sh --command -c -- '
  mount -t cgroup2 cgroup2 /sys/fs/cgroup; mount --make-rshared /
  xtables-set-mode.sh -m legacy
  exec k3s server --node-name node-1 --disable traefik,metrics-server,servicelb,local-storage --disable-helm-controller' | id)
[ -n "$node" ] || { echo "no machine"; exit 1; }
within 60 vx machine exec "$node" -- test -s /etc/rancher/k3s/k3s.yaml
within 90 kube wait --for=condition=Ready node/node-1 --timeout=5s || give_up "k3s runs in a virtax machine" "the node is not Ready"
within 60 kube get serviceaccount default
pass "k3s runs in a virtax machine" "Ready after $(($(now) - t)) ms"

say "a privileged pod that sees new devices and mounts for others"
apply <<'Y'
apiVersion: v1
kind: Pod
metadata: { name: plugin }
spec:
  containers:
    - name: plugin
      image: docker.io/library/alpine:3.22
      command: [sh, -c, "apk add -q e2fsprogs && touch /ready && exec sleep 86400"]
      readinessProbe: { exec: { command: [test, -e, /ready] }, periodSeconds: 1 }
      securityContext: { privileged: true }
      volumeMounts:
        - { name: dev, mountPath: /dev }
        - { name: kubelet, mountPath: /var/lib/kubelet, mountPropagation: Bidirectional }
  volumes:
    - { name: dev, hostPath: { path: /dev } }
    - { name: kubelet, hostPath: { path: /var/lib/kubelet } }
Y
kube wait --for=condition=Ready pod/plugin --timeout=120s >/dev/null || give_up "A privileged pod with shared mounts starts" "not Ready"
pass "A privileged pod with shared mounts starts" ok

disk=$(vx disk create 1G --name vol --json | id); vx disk wait "$disk" >/dev/null
vx machine plug "$node" block vol "$disk" >/dev/null || give_up "The disk plugs into the node" refused
seen() { kube exec plugin -- sh -c "$find_dev" sh vol; }
within 20 seen || give_up "The plugin pod sees the new disk" "$(kube exec plugin -- sh -c 'ls /dev/vd*; grep . /sys/block/vd*/serial' 2>&1)"
d=$(seen | tr -d '\r\n'); pass "The plugin pod sees the new disk" "$d"
at=/var/lib/kubelet/spike-vol
out=$(kube exec plugin -- sh -c "mkfs.ext4 -q $d && mkdir -p $at && mount $d $at && echo hello > $at/f && sync" 2>&1) || give_up "The plugin pod formats and mounts it" "$out"
pass "The plugin pod formats and mounts it" ok
vx machine exec "$node" -- grep -q " $at " /proc/mounts && pass "The mount reaches the node" ok || fail "The mount reaches the node" "not in the node's /proc/mounts"

say "another pod uses it"
apply <<'Y'
apiVersion: v1
kind: Pod
metadata: { name: app }
spec:
  terminationGracePeriodSeconds: 0
  containers:
    - name: app
      image: docker.io/library/alpine:3.22
      command: [sleep, "86400"]
      volumeMounts: [{ name: v, mountPath: /data }]
  volumes: [{ name: v, hostPath: { path: /var/lib/kubelet/spike-vol } }]
Y
kube wait --for=condition=Ready pod/app --timeout=60s >/dev/null || give_up "An app pod starts on the volume" "not Ready"
is "An app pod reads the volume" hello "$(kube exec app -- cat /data/f | tr -d '\r\n')"
kube exec app -- sh -c 'echo bye > /data/f; sync'

say "take it away again"
kube delete pod app --wait=true >/dev/null
out=$(kube exec plugin -- umount "$at" 2>&1) && pass "The plugin pod unmounts it" ok || fail "The plugin pod unmounts it" "$out"
vx machine unplug "$node" vol >/dev/null
within 20 gone "$node" vol && pass "The disk leaves the node" ok || fail "The disk leaves the node" "$(vx machine get "$node" | grep -i waiting)"
kube get --raw /readyz >/dev/null && pass "k3s is still well" ok || fail "k3s is still well" "not ready"
finish
