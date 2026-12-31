#!/usr/bin/env bash
# Puts a one-server virtax on this host, over SSH to itself. Only for a host you can throw away.
set -euo pipefail
version=${VIRTAX_VERSION:-0.1.29}
files=https://storage.googleapis.com/virtax-releases
installer=virtax-install-linux-x86_64

echo "kernel $(uname -r), $(nproc) processors"; free -h; df -h /
[ -e /dev/kvm ] || { echo "this host has no /dev/kvm" >&2; exit 1; }

read -r card address < <(ip -4 -j route get 1.1.1.1 | jq -r '.[0] | "\(.dev) \(.prefsrc)"')

mkdir -p ~/.ssh; chmod 700 ~/.ssh; chmod go-w ~
[ -f ~/.ssh/id_ed25519 ] || ssh-keygen -q -t ed25519 -N '' -f ~/.ssh/id_ed25519
cat ~/.ssh/id_ed25519.pub >> ~/.ssh/authorized_keys; chmod 600 ~/.ssh/authorized_keys
sudo systemctl start ssh
ssh-keyscan -H "$address" >> ~/.ssh/known_hosts 2>/dev/null

# Docker on the runner drops forwarded packets, so let the machines' block (10.64.0.0/10) out.
sudo sysctl -qw net.ipv4.conf.all.rp_filter=2
sudo iptables -I FORWARD -s 10.64.0.0/10 -j ACCEPT
sudo iptables -I FORWARD -d 10.64.0.0/10 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT

curl -fsSLO --retry 3 "$files/releases/$version/$installer"
curl -fsSLO --retry 3 "$files/releases/$version/SHA256SUMS"
grep " $installer\$" SHA256SUMS | sha256sum -c
chmod +x "$installer"
rm -f cluster.toml
"./$installer" init --example single-node
sed -i -e "s/ubuntu@192\.0\.2\.10/$USER@$address/" -e "s/192\.0\.2\.10/$address/g" \
  -e "s/^outside = .*/outside = \"$card\"/" cluster.toml
# The example asks for the newest virtax, whatever the installer's own version is.
sed -i "s/^version = \"latest\"/version = \"$version\"/" cluster.toml
grep -qx "version = \"$version\"" cluster.toml || { echo "cluster.toml does not name the version $version" >&2; exit 1; }
"./$installer" up cluster.toml
curl -fsSL --retry 3 "$files/install-vx.sh" | VIRTAX_VERSION=$version sh
