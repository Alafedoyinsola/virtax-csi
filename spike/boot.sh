#!/usr/bin/env bash
# How often does a machine on worker-1, a server that is a virtual machine itself, never get to its command? With 1 and 2 processors.
set -Euo pipefail
. "$(dirname "$0")/lib.sh"
base=$(vx disk from-image docker.io/library/alpine:3.22 --name alpine --json | id); vx disk wait "$base" >/dev/null
answers() { timeout 5 vx machine exec "$m" -- true; }
for try in 1 2 3 4 5 6; do for cpus in 1 2; do
  disk=$(vx disk copy "$base" --name "b-$try-$cpus" --json | id); vx disk wait "$disk" >/dev/null; t=$(now)
  m=$(timeout 40 vx machine create "$disk" --name "m-$try-$cpus" --on worker-1 --cpus $cpus --memory 1G --json --command sleep --command infinity | id)
  if within 30 answers; then pass "$cpus processors, try $try" "$(($(now) - t)) ms"
  else
    fail "$cpus processors, try $try" "$(vx machine get "$m" | grep -E 'Phase|Waiting' | tr -s ' \n' ' ')"
    ssh ubuntu@10.9.0.21 "sudo journalctl --no-pager -u virtax-worker --since -60s | grep -E '$m|WARN|ERROR' | tail -n 12 | cut -c1-400; sudo find /var/lib/virtax /run/virtax -path '*$m*' 2>/dev/null | head; sudo find /var/lib/virtax /run/virtax -path '*$m*' -type f \( -name '*console*' -o -name '*serial*' -o -name '*log*' \) -exec tail -n 25 {} + 2>/dev/null | cut -c1-250; top -bn1 | head -12"
  fi
  vx machine stop "$m" --force >/dev/null 2>&1
done; done
finish
