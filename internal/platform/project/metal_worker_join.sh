#!/usr/bin/env bash
# Joins this machine to its managed Kubernetes cluster. Run it as root on the delivered machine.
# It holds a bootstrap token that ends at @EXPIRES@: do not store it, and delete it after use.
set -euo pipefail
umask 077

NODE_IP='@NODE_IP@'
DATA_MAC='@DATA_MAC@'
API='@API@'
KUBERNETES='@VERSION@'
TOKEN_ID='@TOKEN_ID@'
EXPIRES='@EXPIRES_UNIX@'
MARK='# Written by ProxCloud for a Metal worker'

fail() { echo "Not joined: $*" >&2; exit 1; }

[ "$(id -u)" = 0 ] || fail 'run this script as root'
[ "$(date +%s)" -lt "$EXPIRES" ] || fail 'this script has expired, or the clock of this machine is wrong. Ask for another script'

# The machine: the leased address on the enrolled network card.
interface="$(ip -o -4 addr show | awk -v ip="$NODE_IP" '{ split($4, a, "/"); if (a[1] == ip) { print $2; exit } }')"
[ -n "$interface" ] || fail "no network interface has the leased address $NODE_IP. This is not the machine of the lease"
[ "$(tr 'A-F' 'a-f' < "/sys/class/net/$interface/address")" = "$DATA_MAC" ] || fail "$interface is not the enrolled network card. This is not the machine of the lease"

# The system image.
# shellcheck disable=SC1091
. /etc/os-release
case "${ID:-}-${VERSION_ID:-}" in
  ubuntu-24.04 | ubuntu-26.04) ;;
  *) fail "this system is ${PRETTY_NAME:-unknown}. Use Ubuntu 24.04 or 26.04" ;;
esac
[ "$(dpkg --print-architecture)" = amd64 ] || fail 'only amd64 machines can join'
[ "$(stat -fc %T /sys/fs/cgroup)" = cgroup2fs ] || fail 'this system does not use cgroup v2'
[ -z "$(swapon --noheadings --show=NAME)" ] || fail 'swap is on. Turn it off here and in /etc/fstab, then run the script again'
[ ! -e /etc/kubernetes/kubelet.conf ] || fail 'this machine already belongs to a cluster (/etc/kubernetes/kubelet.conf)'
[ -z "$(ls -A /etc/kubernetes/manifests 2>/dev/null)" ] || fail 'this machine already runs a control plane (/etc/kubernetes/manifests)'
if command -v containerd >/dev/null && ! grep -qsF "$MARK" /etc/containerd/config.toml; then
  fail 'containerd is already in use on this machine. Join a machine with a clean installation'
fi

# The way to the cluster: its API and the tunnel of its control plane.
for port in 6443 8132; do
  timeout 10 bash -c "exec 3<>/dev/tcp/${API%:*}/$port" 2>/dev/null || fail "the cluster does not answer at ${API%:*}, TCP port $port"
done

install -d -m 0755 /etc/containerd /etc/apt/keyrings
cat > /etc/containerd/config.toml <<EOF
$MARK
version = 3
[plugins.'io.containerd.cri.v1.images']
image_pull_with_sync_fs = true
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc]
runtime_type = 'io.containerd.runc.v2'
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc.options]
SystemdCgroup = true
EOF
printf '%s\n' overlay br_netfilter > /etc/modules-load.d/proxcloud-kubernetes.conf
modprobe -a overlay br_netfilter
printf '%s = 1\n' net.ipv4.ip_forward net.bridge.bridge-nf-call-iptables net.bridge.bridge-nf-call-ip6tables > /etc/sysctl.d/90-proxcloud-kubernetes.conf
# As on the VM workers (images/README.md): without it some containers cannot be stopped on Ubuntu 26.04.
[ "$VERSION_ID" != 26.04 ] || echo 'kernel.apparmor_restrict_unprivileged_unconfined = 0' >> /etc/sysctl.d/90-proxcloud-kubernetes.conf
sysctl -q -e -p /etc/sysctl.d/90-proxcloud-kubernetes.conf

export DEBIAN_FRONTEND=noninteractive
apt_get() { apt-get -q -y -o DPkg::Lock::Timeout=120 -o Dpkg::Options::=--force-confold "$@"; }
apt_get update
apt_get install ca-certificates curl
archive="https://pkgs.k8s.io/core:/stable:/v${KUBERNETES%.*}/deb/"
curl -fsSL --retry 3 -o /etc/apt/keyrings/proxcloud-kubernetes.asc "${archive}Release.key"
curl -fsSL --retry 3 -o /etc/apt/keyrings/proxcloud-containerd.asc https://download.docker.com/linux/ubuntu/gpg
cat > /etc/apt/sources.list.d/proxcloud-kubernetes.list <<EOF
deb [arch=amd64 signed-by=/etc/apt/keyrings/proxcloud-kubernetes.asc] $archive /
deb [arch=amd64 signed-by=/etc/apt/keyrings/proxcloud-containerd.asc] https://download.docker.com/linux/ubuntu $VERSION_CODENAME stable
EOF
chmod 0644 /etc/containerd/config.toml /etc/modules-load.d/proxcloud-kubernetes.conf /etc/sysctl.d/90-proxcloud-kubernetes.conf \
  /etc/apt/keyrings/proxcloud-*.asc /etc/apt/sources.list.d/proxcloud-kubernetes.list
apt_get update
apt_get install --allow-downgrades --allow-change-held-packages conntrack ethtool iptables socat containerd.io "kubelet=$KUBERNETES-*" "kubeadm=$KUBERNETES-*"
apt-mark hold containerd.io kubelet kubeadm >/dev/null
systemctl enable -q containerd kubelet
systemctl restart containerd

# What an earlier try left. Its private key stays only with the same token: a request is bound to the token that made it.
systemctl stop kubelet
grep -qsF "token: $TOKEN_ID." /etc/kubernetes/bootstrap-kubelet.conf || rm -f /var/lib/kubelet/pki/kubelet-client.key.tmp
rm -f /etc/kubernetes/bootstrap-kubelet.conf /etc/kubernetes/pki/ca.crt

config="$(mktemp /run/proxcloud-metal-join.XXXXXX)"
trap 'rm -f "$config"' EXIT
cat > "$config" <<'EOF'
@CONFIG@
EOF
kubeadm join --config "$config"
echo 'Joined. The portal shows the machine as active once its node is ready.'
