#!/bin/sh
# A desktop template must show a greeter on the display every server gets (vga: std, as this build VM has): the
# kernel needs a driver for that display and the display manager must start. The smoke test cannot see either.
[ "$(systemctl get-default)" = graphical.target ] || { echo "desktop check: the default target is not graphical.target" >&2; exit 1; }
systemctl start display-manager.service
tries=0
until systemctl is-active --quiet display-manager.service && ls /sys/class/drm/card*-* >/dev/null 2>&1; do
  tries=$((tries + 1))
  [ "$tries" -lt 60 ] || { echo "desktop check: no running display manager with a display connector after 120 s" >&2; exit 1; }
  sleep 2
done
