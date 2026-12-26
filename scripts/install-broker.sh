#!/usr/bin/env bash
# Adds the broker to the virtax that scripts/install-virtax.sh put on this host, for one Kubernetes cluster.
# usage: install-broker.sh CLUSTER IMAGE   (the image has to be in this host's Docker). Writes the cluster's token to .token.
set -euo pipefail
cluster=$1 image=$2
. spike/lib.sh
address=$VIRTAX_API
docker run -d --name registry -p 5000:5000 docker.io/library/registry:2 >/dev/null
docker tag "$image" localhost:5000/virtax-csi:e2e
until curl -fs localhost:5000/v2/ >/dev/null; do sleep 0.2; done
docker push -q localhost:5000/virtax-csi:e2e

umask 077; openssl rand -hex 24 | tr -d '\n' > .token
echo "::add-mask::$(cat .token)"
store=$(printf %s "$VIRTAX_API_KEY" | vx secret store create --name virtax-csi --secret API_KEY=- --json | jq -r .id)
vx secret set "$store/TOKEN" < .token
cat >> cluster.toml <<T

[[cluster.host_services]]
name = "virtax-csi"
at = "10.64.255.210"
image = "$address:5000/virtax-csi:e2e"
args = ["broker"]
config = { clusters = { "$cluster" = "TOKEN" } }
variables = { VIRTAX_API = "$address", VIRTAX_API_KEY = { store = "$store", name = "API_KEY" }, TOKEN = { store = "$store", name = "TOKEN" } }
T
./virtax-install-linux-x86_64 up cluster.toml
log=/var/lib/virtax/services/host/virtax-csi/log
for _ in $(seq 60); do sudo grep -rqs "listens on" "$log" && break; sleep 0.5; done
sudo sh -c "tail -n 5 $log 2>/dev/null || tail -n 5 $log/*"
sudo grep -rqs "listens on" "$log" || { echo "the broker does not listen" >&2; exit 1; }
