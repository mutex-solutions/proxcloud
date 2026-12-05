#!/bin/sh
# Debian with a desktop: Xfce and the LightDM greeter, started at boot (images/README.md).
export DEBIAN_FRONTEND=noninteractive
apt-get -y -qq install task-xfce-desktop lightdm
df -Pk /
systemctl set-default graphical.target
