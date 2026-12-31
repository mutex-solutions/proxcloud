#!/bin/sh
# Takes this machine out of its Kubernetes cluster. Run it as root after the portal has drained the machine.
# It removes the pods, the certificates and the kubelet's folder. Other files, and the packages, stay.
set -eu
[ "$(id -u)" = 0 ] || { echo "Run this script as root." >&2; exit 1; }
systemctl disable --now kubelet
kubeadm reset --force --cri-socket unix:///run/containerd/containerd.sock
# /run/cilium stays until the restart: Cilium keeps the machine's cgroup tree mounted in it.
rm -f /etc/cni/net.d/05-cilium.conflist
for link in cilium_vxlan cilium_host; do
  ip link delete "$link" 2>/dev/null || true
done
echo "Done. Restart the machine: that clears the network rules and mounts which are still there."
