#!/usr/bin/env bash
# Sets up three nodes and the database, and records e2e/scenes.sh, the first part of the video, on them.
set -Euo pipefail
. "$(dirname "$0")/../spike/lib.sh"
nodes=3 memory=2560M
. "$(dirname "$0")/cluster.sh"
apply < e2e/database.yaml
for n in 2 3; do apply <<Y
{ apiVersion: v1, kind: Pod, metadata: { name: pull-$n }, spec: { restartPolicy: Never, nodeSelector: { kubernetes.io/hostname: node-$n }, initContainers: [{ name: a, image: "docker.io/library/alpine:3.22", command: ["true"] }], containers: [{ name: b, image: "docker.io/library/postgres:17-alpine", command: ["true"] }] } }
Y
done
kube rollout status statefulset/db --timeout=120s >/dev/null || give_up "A database starts" "it does not"
kube wait --for=jsonpath='{.status.phase}'=Succeeded pod/pull-2 pod/pull-3 --timeout=90s >/dev/null || give_up "The images are on both nodes" "they are not"
kube delete pod pull-2 pull-3 >/dev/null
kube exec db-0 -- sync # see failover.sh
declare -p node > .nodes
python3 e2e/record.py results/plain.cast bash e2e/scenes.sh || fail "The scenes" "one of them failed"
finish
