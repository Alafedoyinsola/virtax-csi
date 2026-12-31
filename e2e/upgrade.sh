#!/usr/bin/env bash
# From v0.1.0 to the driver in deploy/virtax-csi.yaml, or in the file TO, while a database is written to. Both images are
# the published ones.
# usage: upgrade.sh NODES   3, or 2: the fewest on which there is room for both controllers
set -Euo pipefail
. "$(dirname "$0")/../spike/lib.sh"
nodes=$1 memory=2560M to=${TO:-deploy/virtax-csi.yaml}
manifest=/tmp/v0.1.0.yaml image=ghcr.io/alafedoyinsola/virtax-csi:v0.1.0
new=$(grep -oE 'ghcr.io/alafedoyinsola/virtax-csi:v[0-9.]+' "$to" | sort -u)
git show v0.1.0:deploy/virtax-csi.yaml > $manifest
. "$(dirname "$0")/cluster.sh"
. "$(dirname "$0")/volumes.sh"
. "$(dirname "$0")/writing.sh"
versions() { kube -n virtax-csi get pods -o json | jq -r '[.items[] | select(.metadata.deletionTimestamp == null) | .spec.containers[] | select(.name == "driver") | .image | sub(".*:"; "")] | unique | join(" ")'; }
who() { kube get pod db-0 -o 'jsonpath={.metadata.uid} on {.spec.nodeName}, restarts: {.status.containerStatuses[0].restartCount}'; }
longest() { kube exec writer -- awk -v from="$1" 'NR > from && $2 - last > most { most = $2 - last } { last = $2 } END { printf "%.1f s", most }' /acknowledged; }

say "with v0.1.0"
is "The driver before" v0.1.0 "$(versions)"
claim old 1Gi; pod app old node-2 || give_up "A pod gets a volume" "it does not start"
in_pod app 'echo from v0.1.0 > /data/f; sync'
apply <<'Y'
{ apiVersion: snapshot.storage.k8s.io/v1, kind: VolumeSnapshot, metadata: { name: old }, spec: { volumeSnapshotClassName: virtax, source: { persistentVolumeClaimName: old } } }
Y
kube wait --for=jsonpath='{.status.readyToUse}'=true volumesnapshot/old --timeout=60s >/dev/null || give_up "A snapshot" "it is not ready"
in_pod app 'echo later > /data/f; sync'
app=$(kube get pod app -o 'jsonpath={.metadata.uid}')

say "the install file of ${new##*:} is applied"
for n in $(seq "$nodes"); do docker save "$new" | vx machine exec "${node[$n]}" --input -- ctr -n k8s.io images import - >/dev/null || give_up "The new image is on node-$n" "it is not"; done
was=$(who) before=$(written) t=$(now)
apply < "$to" && pass "Kubernetes takes it" ok || fail "Kubernetes takes it" "it does not"
for part in ds/node deploy/controller; do
  if kube -n virtax-csi rollout status $part --timeout=150s >/dev/null 2>&1; then pass "$part is changed" "$((($(now) - t) / 1000)) s after it was applied"
  else
    fail "$part is changed" "not after $((($(now) - t) / 1000)) s"
    kube -n virtax-csi get pods -o wide; kube -n virtax-csi get events --field-selector reason=FailedScheduling | tail -n 3
  fi
done
is "The driver after" "${new##*:}" "$(versions)"
within 60 beyond $(($(written) + 100)) || give_up "The database is written to" "it is not"
is "The database is the same pod, and was never restarted" "$was" "$(who)"
note "The longest that it kept anybody waiting" "$(longest "$before")"
intact "After the upgrade"

say "what v0.1.0 made"
is "The pod with a volume was left alone" "$app" "$(kube get pod app -o 'jsonpath={.metadata.uid}')"
is "It reads and writes" "later still" "$(in_pod app 'echo still >> /data/f; sync; xargs < /data/f')"
kube patch pvc old --type merge -p '{"spec":{"resources":{"requests":{"storage":"3Gi"}}}}' >/dev/null
big() { [ "$(in_pod app "df -m /data | awk 'END { print (\$2 > 2800) }'")" = 1 ]; }
within 90 big && pass "Its volume grows under it" "$(in_pod app 'df -h /data | tail -1')" || fail "Its volume grows under it" "$(in_pod app 'df -h /data | tail -1')"
kube delete pod app --wait=true >/dev/null
pod moved old node-1 && is "Its volume moves to another node" "later still" "$(in_pod moved 'xargs < /data/f')" || fail "Its volume moves to another node" "the pod does not start"
claim restored 1Gi VolumeSnapshot old
pod restored restored node-2 && is "The snapshot has the data of then" "from v0.1.0" "$(in_pod restored 'cat /data/f')" || fail "The snapshot has the data of then" "the pod does not start"
claim fresh 1Gi; pod fresh fresh node-1 && pass "A new volume is made" "$(in_pod fresh 'df -h /data | tail -1')" || fail "A new volume is made" "the pod does not start"
kube delete pod moved restored fresh --wait=true >/dev/null; kube delete volumesnapshot old --wait=true >/dev/null; kube delete pvc old restored fresh --wait=true >/dev/null
only_the_database() { [ "$(ours)" = 1 ]; }
within 60 only_the_database && pass "They are removed, and no disk is left behind" ok || fail "They are removed, and no disk is left behind" "there are $(ours) disks, and one is in use"

if [ "$nodes" = 3 ]; then
  survive "The machine is killed" 3 vx machine stop "${node[3]}" --force
  finish; exit
fi

say "the broker is changed too"
docker tag "$new" localhost:5000/virtax-csi:new; docker push -q localhost:5000/virtax-csi:new
sed -i 's|/virtax-csi:e2e"|/virtax-csi:new"|' cluster.toml
was=$(who) before=$(written) t=$(now)
timeout 300 ./virtax-install-linux-x86_64 up cluster.toml > /tmp/up 2>&1; code=$?
note "virtax-install up" "ended with $code after $((($(now) - t) / 1000)) s"
grep -vE '^ +ok:|warning:' /tmp/up | cut -c1-250
vx machine list
within 180 beyond $(($(written) + 100)) && note "The database" "takes rows. The longest that it kept anybody waiting: $(longest "$before")" || note "The database" "takes no rows"
note "Its pod" "it was $was, and is $(who)"
finish
