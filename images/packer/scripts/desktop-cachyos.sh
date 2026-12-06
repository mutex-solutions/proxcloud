#!/bin/sh
# CachyOS with a desktop: KDE Plasma and the SDDM greeter, started at boot (images/README.md). The server
# image boots to multi-user.target; the last line changes that.
pacman -S --noconfirm --needed plasma-desktop sddm konsole dolphin cachyos-kde-settings
df -Pk /
systemctl enable sddm
systemctl set-default graphical.target
