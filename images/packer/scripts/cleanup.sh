#!/bin/sh
# Clean state: a clone must boot as a new machine and run cloud-init from scratch.
if command -v apt-get >/dev/null; then
  apt-get -y -qq autoremove --purge
  apt-get clean
  rm -rf /var/lib/apt/lists/*
else
  # The pacman family. The package cache is removed by hand: pacman's own "clean all" asks a question whose
  # default answer is No, so with --noconfirm it removes nothing. Without the keyring, each clone makes its own
  # at first boot.
  rm -rf /var/cache/pacman/pkg/* /etc/pacman.d/gnupg
fi
rm -rf /tmp/* /var/tmp/*
cloud-init clean --logs --seed
rm -f /etc/ssh/ssh_host_*
# Debian's ssl-cert package (a desktop brings it in with cups) makes a self-signed key when it is installed. No
# two servers may share that key: the key, its certificate and the hash link to it go. Elsewhere this removes nothing.
rm -f /etc/ssl/private/ssl-cert-snakeoil.key /etc/ssl/certs/ssl-cert-snakeoil.pem
find /etc/ssl/certs -lname ssl-cert-snakeoil.pem -delete
# Docker names its engine, and containerd itself, at the first start: no two servers may share those names either.
if [ -d /var/lib/docker ]; then
  systemctl stop docker.socket docker.service containerd.service
  if [ "${PC_PRIVATE_RUNNER_BUILD:-}" = 1 ]; then
    # Keep only the reviewed, preloaded public image layers on this private build. Never a live container or login.
    test -z "$(ls -A /var/lib/docker/containers)"
    rm -f /var/lib/docker/engine-id
    rm -rf /root/.docker /home/*/.docker /var/lib/docker/network/files
  else
    rm -rf /var/lib/docker /var/lib/containerd
  fi
fi
truncate -s 0 /etc/machine-id
rm -f /var/lib/dbus/machine-id
# The random seed, systemd's credential secret and the login records of the build's SSH sessions (the runner's address).
# The seed's unit is stopped first: it writes a new seed when it stops, else at the power-off, after this script.
systemctl stop systemd-random-seed.service || true
rm -f /var/lib/systemd/random-seed /var/lib/systemd/credential.secret /var/lib/lastlog/* /var/lib/wtmpdb/*
find /var/log -type f -exec truncate -s 0 {} +
rm -f /home/*/.bash_history /root/.bash_history
rm -rf /home/*/.ssh /root/.ssh
# Admission: a nearly full root filesystem never becomes a template (under `sh -eu` this stops the build).
MIN_FREE_KIB=1048576
set -- $(df -Pk / | tail -n 1)
[ "$4" -ge "$MIN_FREE_KIB" ] || { echo "template refused: root filesystem has $4 KiB free, needs $MIN_FREE_KIB" >&2; exit 1; }
fstrim -av || true
sync
