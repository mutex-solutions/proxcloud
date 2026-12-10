#!/bin/sh
# CachyOS with a desktop: KDE Plasma and the SDDM greeter, started at boot (images/README.md). The server
# image boots to multi-user.target; the last line changes that.
# cachyos-kde-settings needs cachyos-settings, which conflicts with the server image's cachyos-server-settings, and
# --noconfirm answers no to removing it. Remove it first, with the dependency check, so pacman stops the build if
# anything still needs it; its files are tuning only (sysctl, journald, udev), none of them the export keeps.
if pacman -Q cachyos-server-settings >/dev/null 2>&1; then pacman -R --noconfirm cachyos-server-settings; fi
pacman -S --noconfirm --needed plasma-desktop sddm konsole dolphin cachyos-kde-settings
df -Pk /
# The export's cold boot refuses any active swap (images/vm_export/coldboot_guest.py, no_active_swap). cachyos-settings
# depends on zram-generator and ships /usr/lib/systemd/zram-generator.conf (zram0 the size of RAM): run 48667401787
# booted both clones with that swap. zram-generator reads the first zram-generator.conf it finds, /etc before
# /usr/lib, and an empty one configures no device. The package's xswap-generator makes swap on a kernel with xswap;
# a /dev/null link masks a generator. The reload runs the generators again, so the check sees the next boot's units.
: > /etc/systemd/zram-generator.conf
mkdir -p /etc/systemd/system-generators
ln -sf /dev/null /etc/systemd/system-generators/xswap-generator
systemctl daemon-reload
[ -z "$(systemctl list-units --all --type=swap --plain --no-legend)" ] && [ "$(wc -l < /proc/swaps)" -eq 1 ] || {
  echo "desktop: a swap unit or an active swap after the zram override" >&2; systemctl list-units --all --type=swap >&2
  cat /proc/swaps >&2; exit 1; }
systemctl enable sddm
systemctl set-default graphical.target
