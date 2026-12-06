#!/bin/sh
# The template contract (images/README.md) for the pacman family: guest agent and current packages.
cloud-init status --wait || true
# As in base.sh: the room before and after the upgrade goes to the build log, and under `sh -eu` a pacman that
# runs out of space stops the build here.
df -Pk /
pacman -Syu --noconfirm
pacman -S --noconfirm --needed qemu-guest-agent cloud-guest-utils
df -Pk /
systemctl enable qemu-guest-agent
# `cipassword` must be enough to log in. The vendor image turns password SSH off in its cloud-init defaults, and
# the first boot of this build VM already wrote that into an sshd drop-in that `cloud-init clean` keeps. The
# last line stops the build if password login is still off, wherever the setting comes from.
sed -i '/^ssh_pwauth:/d' /etc/cloud/cloud.cfg.d/99-cachyos.cfg
rm -f /etc/ssh/sshd_config.d/50-cloud-init.conf
sshd -T | grep -qix 'passwordauthentication yes'
# A rolling distribution: record the kernels and the package count this build took.
ls /usr/lib/modules
pacman -Q | wc -l
