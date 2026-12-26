#!/bin/sh
# What makes a server of a machine with the NVIDIA driver, after nvidia.sh: Docker that can hand the cards to containers,
# and kernel and driver held as one set (images/README.md, "The NVIDIA driver"). A Kubernetes node needs neither.
set -eu
export DEBIAN_FRONTEND=noninteractive
# Docker of another source stays: Ubuntu's package would replace it.
if ! command -v docker >/dev/null; then
  apt-get -y -qq install docker.io docker-compose-v2 docker-buildx
fi
nvidia-ctk runtime configure --runtime=docker
systemctl restart docker
# `proxcloud-gpu upgrade` lifts the hold while it works. The unit puts it back after a power cut in that moment; with
# the hold in place it changes nothing.
cat > /etc/systemd/system/proxcloud-gpu-hold.service <<'END'
[Unit]
Description=Keep the kernel and the NVIDIA driver in step (proxcloud-gpu)
Before=apt-daily.service apt-daily-upgrade.service

[Service]
Type=oneshot
ExecStart=/usr/local/sbin/proxcloud-gpu hold

[Install]
WantedBy=multi-user.target
END
systemctl enable proxcloud-gpu-hold.service
install -d -m 0755 /etc/motd.d
cat > /etc/motd.d/60-proxcloud-gpu <<'END'

NVIDIA driver, Docker and the NVIDIA Container Toolkit are installed. The driver is NVIDIA's software:
  https://www.nvidia.com/en-us/drivers/nvidia-license/ (also in /usr/share/doc/nvidia-kernel-common-*/copyright)
Kernel and driver are held back from apt, because they have to match. To move both to the newest pair:
  sudo proxcloud-gpu upgrade
END
df -Pk /
proxcloud-gpu hold
