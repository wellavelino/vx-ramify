#!/usr/bin/env bash
# Installs a one-server Virtax cluster on this machine with Virtax's own
# installer, and the `vx` command. Made for a GitHub-hosted runner; it changes
# the machine's network and kernel modules, so use a machine you can throw away.
#
# Needs: /dev/kvm, Linux 6.17 or later, sudo without a password.
# Usage: VIRTAX_VERSION=0.1.27 ./scripts/virtax-up.sh
set -euo pipefail

WORK=${VIRTAX_WORK:-$HOME/virtax-one}
POOL=${VIRTAX_POOL:-24GiB}
RELEASES=https://storage.googleapis.com/virtax-releases
export VIRTAX_VERSION=${VIRTAX_VERSION:-0.1.27}

die() { echo "virtax-up.sh: $*" >&2; exit 1; }
[ -e /dev/kvm ] || die "no /dev/kvm"
[ "$(printf '%s\n' 6.17 "$(uname -r)" | sort -V | head -n 1)" = 6.17 ] || die "needs Linux 6.17 or later, this is $(uname -r)"
sudo -n true || die "needs sudo without a password"

me=$(whoami)@127.0.0.1
if ! ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new "$me" true 2>/dev/null; then
  command -v sshd >/dev/null || { sudo apt-get update -q && sudo apt-get install -y -q openssh-server; }
  mkdir -p ~/.ssh && chmod 700 ~/.ssh
  [ -f ~/.ssh/id_ed25519 ] || ssh-keygen -t ed25519 -N "" -f ~/.ssh/id_ed25519 -q
  cat ~/.ssh/id_ed25519.pub >>~/.ssh/authorized_keys
  chmod 600 ~/.ssh/authorized_keys
  chmod go-w ~
  sudo systemctl start ssh
  ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new "$me" true || die "cannot ssh to this machine"
fi

mkdir -p "$WORK" && cd "$WORK"
curl -fsSL "$RELEASES/install-virtax-install.sh" | sh
curl -fsSL "$RELEASES/install-vx.sh" | sh
[ -f cluster.toml ] || ./virtax-install init --example single-node

card=$(ip route show default | awk '{print $5; exit}')
addr=$(ip -4 -o addr show dev "$card" | awk '{split($4, a, "/"); print a[1]; exit}')
sed -i -E \
  -e "s|^( *)ssh = .*|\1ssh = \"$me\"|" \
  -e "s|^( *)at = .*|\1at = \"$addr\"|" \
  -e "s|^( *)blocks = .*|\1blocks = [\"$addr/32\"]|" \
  -e "s|^( *)outside = .*|\1outside = \"$card\"|" \
  -e "s|^( *)addresses = \[.*\]|\1addresses = [\"$addr\"]|" \
  -e "s|^version = .*|version = \"$VIRTAX_VERSION\"|" \
  -e "s|size = \"[0-9]+GiB\"|size = \"$POOL\"|" cluster.toml
./virtax-install up cluster.toml

cat >env.sh <<EOF
export PATH="$HOME/.local/bin:\$PATH"
export VIRTAX_API="$addr"
export VIRTAX_API_KEY="\$(cat "$WORK/.virtax-state/api-key")"
EOF
# shellcheck source=/dev/null
. ./env.sh
vx node list
echo "Virtax is up. Next: source $WORK/env.sh"
