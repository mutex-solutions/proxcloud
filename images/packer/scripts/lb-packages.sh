#!/bin/sh
# What a load balancer appliance runs, in the image and switched off (images/README.md, "Load balancer packages").
# The portal clones its appliances, and the installer the sandbox entry, from this image. With the packages inside,
# an appliance is ready at its first boot and downloads nothing; without them it installs them from the
# distribution's mirror at first boot, which takes minutes and fails where the appliance reaches no mirror.
export DEBIAN_FRONTEND=noninteractive
# The names are those of the portal's own install lines (internal/cloud/pve: lb.go, lbpair.go, lblvs.go), with the
# same options, so an appliance of this image is what apt gives one without it: recommended packages come along.
# ipvsadm is one of them (keepalived's) and is named because the UDP service compares the kernel's table with it.
# The package lists are base.sh's, of a moment ago.
PACKAGES="haproxy socat keepalived iproute2 nftables ipvsadm"
apt-get -y -qq install $PACKAGES
# Off, and not masked: a server that a customer makes from this image runs no HAProxy and no keepalived, and its
# owner can still enable them. On an appliance the portal starts and enables both when it loads its first
# configuration. An upgrade of a package leaves a unit that is switched off as it is.
systemctl disable --now haproxy.service keepalived.service
# An appliance must have HAProxy up after a boot, under every portal. A portal from v0.20.0 enables the unit when it
# loads a configuration; an older one only starts it, and a HAProxy that is started and switched off is down after
# the appliance's next boot. So the image starts it at boot, where the portal's backup of a configuration exists:
# every portal's apply writes that file before it moves a configuration in, and no server of a customer has it.
# There the unit is skipped (its condition is not met; that is no failure) and HAProxy stays off.
tee /etc/systemd/system/proxcloud-lb-haproxy.service >/dev/null <<'UNIT'
[Unit]
Description=HAProxy of a ProxCloud load balancer appliance, started at boot
ConditionPathExists=/etc/haproxy/haproxy.cfg.old

[Service]
Type=oneshot
ExecStart=/usr/bin/systemctl --no-block start haproxy.service

[Install]
WantedBy=multi-user.target
UNIT
systemctl enable proxcloud-lb-haproxy.service
# Admission. This runs under `sh -eu`: an image that is only half prepared never becomes a template. On such an
# image the portal would fall back to the slow install on every appliance, and nobody would see why.
for package in $PACKAGES; do
  status=$(dpkg-query -W -f='${Status}' "$package" 2>/dev/null || true)
  [ "$status" = "install ok installed" ] || { echo "template refused: package $package is '$status', not installed" >&2; exit 1; }
done
for unit in haproxy.service keepalived.service; do
  state=$(systemctl is-enabled "$unit" 2>/dev/null || true)
  [ "$state" = disabled ] || { echo "template refused: $unit is '$state', not disabled" >&2; exit 1; }
  ! systemctl is-active -q "$unit" || { echo "template refused: $unit runs" >&2; exit 1; }
done
df -Pk /
