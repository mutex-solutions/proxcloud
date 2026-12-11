#!/bin/sh
# Ubuntu with a desktop: ubuntu-desktop-minimal (GNOME and the GDM greeter, with its recommends: Firefox is the snap,
# as on Ubuntu Desktop), started at boot (images/README.md).
export DEBIAN_FRONTEND=noninteractive
# The cloud image's kernel is linux-virtual. On 24.04 its display driver for the server's vga std (bochs) is in
# linux-modules-extra: linux-generic carries it into every later kernel, and the running kernel gets its own copy
# so desktop-check.sh can see a display connector before the first reboot. On 26.04 bochs is in linux-modules.
if ! modinfo bochs >/dev/null 2>&1; then
  apt-get -y -qq install linux-generic "linux-modules-extra-$(uname -r)"
  modprobe bochs
fi
apt-get -y -qq install ubuntu-desktop-minimal
df -Pk /
# The export's cold boot refuses any active swap (images/vm_export/coldboot_guest.py, no_active_swap). Ubuntu
# enables none on a desktop that its installer did not make (no /swap.img, no zram): stop the build if that changes.
systemctl daemon-reload
[ -z "$(systemctl list-units --all --type=swap --plain --no-legend)" ] && [ "$(wc -l < /proc/swaps)" -eq 1 ] || {
  echo "desktop: a swap unit or an active swap after the desktop install" >&2; systemctl list-units --all --type=swap >&2
  cat /proc/swaps >&2; exit 1; }
# gdm3's postinst makes display-manager.service its alias (24.04's gdm.service has no [Install] to enable).
systemctl set-default graphical.target
