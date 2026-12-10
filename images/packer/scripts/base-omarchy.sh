#!/bin/sh
# The template contract (images/README.md) on Omarchy as its ISO installed it: no guest agent, no cloud-init, and
# a user whose sudo asks for the password of this build.
timeout 600 systemctl is-system-running --wait || true
# The hosts this system takes packages from, for the build log: the installer's last step puts the release's
# channel (`stable` on the release ISO) in place of the mirror named in user_configuration.json.
grep -h '^Server' /etc/pacman.conf /etc/pacman.d/mirrorlist || true
# The installer names the channel without syncing it: the system has no package database yet. A sync followed by
# `pacman -S` alone would be a partial upgrade (new packages against the release's old libraries), so the whole
# system is upgraded to the channel first and the template is the current `stable` channel, not the ISO's release.
# Omarchy's pacman hook aborts a direct `-Syu` unless OMARCHY_ALLOW_DIRECT_PACMAN=1 (its documented bypass;
# `omarchy update` itself is interactive and ends by asking for a reboot). A failed sync or upgrade stops the
# build here (`sh -eu`) with pacman's own error, before any package is added.
df -Pk /
OMARCHY_ALLOW_DIRECT_PACMAN=1 pacman -Syu --noconfirm
pacman -S --noconfirm --needed qemu-guest-agent cloud-init cloud-guest-utils
df -Pk /
# Omarchy ships logind.conf.d/10-ignore-power-button.conf (HandlePowerKey=ignore; its power menu is bound in a
# Hyprland session only). Proxmox's shutdown of a VM without the agent flag is that key, and Packer ends this
# build with it: ignored, the stop times out and Packer destroys the VM. A later drop-in gives the key its
# systemd default back, logind re-reads its configuration on SIGHUP, and the build stops here if it did not.
mkdir -p /etc/systemd/logind.conf.d
printf '[Login]\nHandlePowerKey=poweroff\n' > /etc/systemd/logind.conf.d/90-proxcloud-power-button.conf
systemctl kill -s HUP systemd-logind.service
sleep 2
busctl get-property org.freedesktop.login1 /org/freedesktop/login1 org.freedesktop.login1.Manager HandlePowerKey | grep poweroff
systemctl enable qemu-guest-agent
# Arch enables no unit of a package it installs. cloud-init 24.3 split one service in two; enable what is there.
systemctl enable cloud-init-local.service cloud-config.service cloud-final.service
for unit in cloud-init-main cloud-init-network cloud-init; do
  if [ -e "/usr/lib/systemd/system/$unit.service" ]; then systemctl enable "$unit.service"; fi
done
# Proxmox hands a server its settings on a NoCloud or ConfigDrive drive; the user the installer made is the
# default user (a server's password and SSH key go to it); the network is written for NetworkManager, which is
# what this system runs.
cat > /etc/cloud/cloud.cfg.d/99-proxcloud.cfg <<'CFG'
datasource_list: [NoCloud, ConfigDrive]
system_info:
  default_user:
    name: omarchy
  network:
    renderers: [network-manager]
    activators: [network-manager]
CFG
# cleanup.sh removes the pacman keyring, whose master key is this build VM's. Each server makes its own at boot.
cat > /etc/systemd/system/proxcloud-pacman-keyring.service <<'UNIT'
[Unit]
Description=Make the pacman keyring of this machine
ConditionPathExists=!/etc/pacman.d/gnupg/trustdb.gpg
Before=cloud-final.service

[Service]
Type=oneshot
ExecStart=/usr/bin/pacman-key --init
ExecStart=/usr/bin/pacman-key --populate

[Install]
WantedBy=multi-user.target
UNIT
systemctl enable proxcloud-pacman-keyring.service
# `cipassword` must be enough to log in over SSH: the build stops if password login is off.
sshd -T | grep -qix 'passwordauthentication yes'
# A snapshot holds the system as it was before cleanup.sh: this build VM's SSH host keys and machine-id. None may
# reach a template. (The installer's own read-only factory snapshot was made before the first boot and stays.)
if command -v snapper >/dev/null; then
  snapshots=$(snapper --csvout -c root list --columns number)
  for number in $snapshots; do
    case "$number" in number | 0) ;; *) snapper -c root delete --sync "$number" ;; esac
  done
fi
# A rolling distribution: record the kernels and the package count this build took.
ls /usr/lib/modules
pacman -Q | wc -l
# The build's static address (the cidata user-data in packer/iso): bound to the build MAC, so no clone would
# use it, but it is this build's and not a server's. NetworkManager keeps the active connection until poweroff.
# The installer's read-only factory snapshot, made before the first boot, still holds a copy.
rm -f /etc/NetworkManager/system-connections/proxcloud-build.nmconnection
# Last, because the sudo that runs this script used the password: the installer's accounts carry this build's
# random password. Lock both. The user gets the sudo without a password that the default user of a cloud image
# has (a server reached with an SSH key alone has no password to give sudo), so the scripts after this one run
# as on every other template, and cloud-init sets a server's own password or key.
printf 'omarchy ALL=(ALL) NOPASSWD:ALL\n' > /etc/sudoers.d/90-proxcloud-default-user
chmod 0440 /etc/sudoers.d/90-proxcloud-default-user
passwd -l omarchy
passwd -l root
