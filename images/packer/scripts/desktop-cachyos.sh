#!/bin/sh
# CachyOS with a desktop: KDE Plasma and the SDDM greeter, started at boot (images/README.md). The server
# image boots to multi-user.target; the last line changes that.
# cachyos-kde-settings needs cachyos-settings, which conflicts with the server image's cachyos-server-settings, and
# --noconfirm answers no to removing it. Remove it first, with the dependency check, so pacman stops the build if
# anything still needs it; its files are tuning only (sysctl, journald, udev), none of them the export keeps.
if pacman -Q cachyos-server-settings >/dev/null 2>&1; then pacman -R --noconfirm cachyos-server-settings; fi
pacman -S --noconfirm --needed plasma-desktop sddm konsole dolphin cachyos-kde-settings
df -Pk /
systemctl enable sddm
systemctl set-default graphical.target
