#!/usr/bin/env bash
# The CSI project's own suite against the driver, with real disks: in a virtax machine, through the broker.
set -Eeuo pipefail
. "$(dirname "$0")/../spike/lib.sh"
net=$(vx network create --name sanity --json | id)
base=$(vx disk from-image docker.io/library/alpine:3.22 --name base --json | id); vx disk wait "$base" >/dev/null
m=$(vx machine create "$base" --name sanity-1 --label csi.virtax.dev/cluster=sanity --net "eth0=$net" --cpus 2 --memory 2G --wait --json -- sleep 86400 | id)
vx machine exec "$m" -- apk add -q blkid e2fsprogs e2fsprogs-extra mount umount
for program in virtax-csi csi-sanity; do
  vx machine exec "$m" --input -- sh -c "cat > /$program && chmod +x /$program" < ".bin/$program"
done
before=$(disks); [ "$before" -ge 1 ] || { echo "the boot disk is not counted"; exit 1; }
set +e
vx machine exec "$m" --input -- sh -c '
  export VIRTAX_API=10.64.255.210 VIRTAX_API_KEY=$(cat)
  /virtax-csi all --endpoint=unix:///csi.sock --cluster=sanity --node-id=sanity-1 --v=2 > /driver.log 2>&1 &
  until [ -S /csi.sock ]; do sleep 0.1; done
  /csi-sanity --csi.endpoint=unix:///csi.sock --csi.testvolumesize=1073741824 --csi.testvolumeexpandsize=2147483648 --ginkgo.no-color' < .token | tee results/sanity.log
code=${PIPESTATUS[0]}
set -e
grep -E '^(Ran |FAIL!|SUCCESS!)' results/sanity.log | while read -r line; do row "$([ "$code" = 0 ] && echo PASS || echo FAIL)" "csi-sanity on real virtax" "$line"; done
[ "$code" = 0 ] || { bad=$((bad + 1)); vx machine exec "$m" -- tail -80 /driver.log; }
is "Disks there are, before and after" "$before" "$(disks)"
finish
