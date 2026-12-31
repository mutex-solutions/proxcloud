#!/usr/bin/env bash
# The network and cloud state of a Kubernetes node image: what the machine it was made in got from its network and seed, and
# no machine cloned from it may keep. Two builds run it as root: k8s-build-config.py puts it in front of
# k8s-build-cleanup.sh, for an image-builder build, and the portal runs it when it adds the NVIDIA driver to a node image
# (internal/templateupdates/nvidia.go).
# Do not apply/restart networking or power off here: Packer must remove its SSH script.
set -euo pipefail
[ "$(id -u)" = 0 ]

# These are standard image-build state locations, not caller-controlled paths.
for directory in /etc/netplan /run/netplan; do
  if [ -d "$directory" ]; then
    while IFS= read -r -d '' file; do
      case "$file" in
        /etc/netplan/*.yaml|/run/netplan/*.yaml) rm -- "$file" ;;
        *) echo 'Refusing unexpected network cleanup path' >&2; exit 1 ;;
      esac
    done < <(find "$directory" -maxdepth 1 -type f -name '*.yaml' -print0)
  fi
done
# Remove installer-generated network/cloud identity and secrets, not cloud-init itself.
for file in /etc/cloud/cloud.cfg.d/99-installer.cfg /etc/cloud/cloud.cfg.d/subiquity-disable-cloudinit-networking.cfg /etc/cloud/cloud.cfg.d/90-installer-network.cfg; do
  [ ! -L "$file" ] || { echo 'Refusing symlink in installer cleanup' >&2; exit 1; }
  rm -f -- "$file"
done
for directory in /var/lib/cloud /run/cloud-init /var/log/installer; do
  [ ! -L "$directory" ] || { echo 'Refusing symlink in build-state cleanup' >&2; exit 1; }
  rm -rf -- "$directory"
done
rm -f -- /var/log/cloud-init.log /var/log/cloud-init-output.log /autoinstall.yaml /etc/cloud/cloud-init.disabled
cloud-init clean --logs --seed --machine-id
rm -f -- /etc/ssh/ssh_host_*
# The random seed, systemd's credential secret and the login records of the build's SSH sessions (the runner's address).
# The seed's unit is stopped first: it writes a new seed when it stops, else at the power-off, after this script.
systemctl stop systemd-random-seed.service || true
rm -f -- /var/lib/systemd/random-seed /var/lib/systemd/credential.secret /var/lib/lastlog/* /var/lib/wtmpdb/*
# Fail closed rather than publishing an image carrying a static build network/seed.
for directory in /etc/netplan /run/netplan; do
  if [ -d "$directory" ]; then
    remaining="$(find "$directory" -maxdepth 1 -type f -name '*.yaml' -print -quit)"
    [ -z "$remaining" ] || { echo 'Static build network cleanup verification failed' >&2; exit 1; }
  fi
done
[ ! -d /var/lib/cloud/seed ]
