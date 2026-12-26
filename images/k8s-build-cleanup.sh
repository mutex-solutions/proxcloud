#!/usr/bin/env bash
# Runs as root only after upstream provisioning, reboot and goss have succeeded, and after k8s-node-cleanup.sh, which
# k8s-build-config.py puts in front of it: what an image-builder build leaves beside the network and cloud state.
# Do not apply/restart networking or power off here: Packer must remove its SSH script.
# The Proxmox builder owns the later VM stop and template conversion phase.
set -euo pipefail
# Make next boot accept only its new cloud-init identity. Do not retain the temporary
# builder's password hash/sudo grant or SSH keys from the seed/installer.
passwd -l builder >/dev/null
usermod -p '!' builder
for directory in /home/builder/.ssh /root/.ssh; do
  [ ! -L "$directory" ] || { echo 'Refusing symlink in temporary SSH cleanup' >&2; exit 1; }
  rm -rf -- "$directory"
done
for file in /etc/sudoers.d/*; do
  [ -f "$file" ] || continue
  if grep -qw builder "$file"; then
    [ ! -L "$file" ] || { echo 'Refusing symlink in sudo cleanup' >&2; exit 1; }
    rm -- "$file"
  fi
done
[ "$(getent shadow builder | cut -d: -f2)" = '!' ]
# Admission: a nearly full root filesystem never becomes a node template (K8S_BUILD_DISK_GIB is small).
MIN_FREE_KIB=1048576
df -Pk /
set -- $(df -Pk / | tail -n 1)
[ "$4" -ge "$MIN_FREE_KIB" ] || { echo "Template refused: root filesystem has $4 KiB free, needs $MIN_FREE_KIB" >&2; exit 1; }
sync
