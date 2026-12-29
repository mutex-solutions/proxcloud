#!/bin/sh
# The NVIDIA driver and the NVIDIA Container Toolkit on Ubuntu 24.04 or 26.04 (images/README.md, "The NVIDIA driver").
# One script for the images ubuntu-2604-nvidia and ubuntu-2404-nvidia and for a server made from a plain image, whose
# owner runs `sudo sh nvidia.sh`. It needs no card. Every package comes from Ubuntu's archive and NVIDIA's repository;
# the driver is NVIDIA's software, under NVIDIA's licence: https://www.nvidia.com/en-us/drivers/nvidia-license/
set -eu
export DEBIAN_FRONTEND=noninteractive
# A long-term branch (Turing cards and newer, to September 2029). Ubuntu builds and signs its module for every kernel of
# both releases, so there is no compiler and no DKMS here. A short-lived branch turns into the next one at an upgrade.
BRANCH=${NVIDIA_BRANCH:-620-server-open}
TOOLKIT=${NVIDIA_TOOLKIT:-1.20.3-1}
. /etc/os-release
case "$ID $VERSION_ID" in
  "ubuntu 24.04" | "ubuntu 26.04") ;;
  *) echo "nvidia: this script is for Ubuntu 24.04 and 26.04, not for $PRETTY_NAME" >&2; exit 1 ;;
esac
# The module packages are for one kernel flavour, and the newest kernel boots, whatever its flavour.
[ "$(ls /boot/vmlinuz-[0-9]* | sed 's/.*-//' | sort -u)" = generic ] || {
  echo "nvidia: a kernel other than Ubuntu's generic one is installed:" /boot/vmlinuz-* >&2; exit 1; }

# A Kubernetes node image has the Kubernetes archive too. Nothing here comes from it, so apt does not see it: apt refuses to
# go on when its key has expired, as the one in every node image published before 2026-12-29 did that day. The files of the
# machine stay as they are; apt reads a copy of the others, taken anew at each call.
sources=$(mktemp -d)
trap 'rm -rf "$sources"' EXIT
apt() {
  rm -f "$sources"/*
  for f in /etc/apt/sources.list.d/*; do
    [ ! -f "$f" ] || grep -q 'pkgs\.k8s\.io' "$f" || cp "$f" "$sources/"
  done
  apt-get -o Dir::Etc::sourceparts="$sources" "$@"
}

apt update -qq
# What is there stays as it is: a Kubernetes node image holds every package it has, and a newer curl would need a newer library.
apt -y -qq install --no-upgrade ca-certificates curl gpg
# NVIDIA's repository is for the toolkit alone. Its key must be exactly the one key with NVIDIA's fingerprint.
install -d -m 0755 /etc/apt/keyrings
curl -fsSL --proto '=https' https://nvidia.github.io/libnvidia-container/gpgkey -o /etc/apt/keyrings/nvidia-container-toolkit.asc
gnupg=$(mktemp -d)
fingerprint=$(gpg --homedir "$gnupg" --show-keys --with-colons /etc/apt/keyrings/nvidia-container-toolkit.asc |
  awk -F: '$1 == "pub" { getline; print $10 }')
rm -rf "$gnupg"
[ "$fingerprint" = C95B321B61E88C1809C4F759DDCAE044F796ECB0 ] || {
  echo "nvidia: the key of nvidia.github.io/libnvidia-container is not NVIDIA's: $fingerprint" >&2; exit 1; }
cat > /etc/apt/sources.list.d/nvidia-container-toolkit.sources <<'END'
Types: deb
URIs: https://nvidia.github.io/libnvidia-container/stable/deb/amd64/
Suites: /
Signed-By: /etc/apt/keyrings/nvidia-container-toolkit.asc
END
apt update -qq
df -Pk /
apt -y -qq install --no-install-recommends "linux-modules-nvidia-$BRANCH-generic" "nvidia-headless-no-dkms-$BRANCH" "nvidia-utils-${BRANCH%-open}"
# The toolkit's unit that lists the cards for container engines fails at every boot of a machine without one.
install -d -m 0755 /etc/systemd/system/nvidia-cdi-refresh.service.d
cat > /etc/systemd/system/nvidia-cdi-refresh.service.d/card.conf <<'END'
[Service]
ExecCondition=/bin/sh -c 'grep -qx 0x10de /sys/bus/pci/devices/*/vendor'
END
apt -y -qq install "nvidia-container-toolkit=$TOOLKIT" "nvidia-container-toolkit-base=$TOOLKIT" "libnvidia-container-tools=$TOOLKIT" "libnvidia-container1=$TOOLKIT"
df -Pk /

cat > /usr/local/sbin/proxcloud-gpu <<'END'
#!/bin/sh
# proxcloud-gpu check | hold | unhold | upgrade: the kernel and the NVIDIA driver move together, or not at all.
#   check    the kernel that boots next has the module of the installed driver libraries
#   hold     apt leaves kernel and driver alone (cloud-init's first upgrade, unattended upgrades, apt upgrade)
#   unhold   gives them back to apt (first: systemctl disable proxcloud-gpu-hold, which holds them again at every boot)
#   upgrade  moves both to the newest pair that Ubuntu has published, and holds them again
set -eu
export DEBIAN_FRONTEND=noninteractive LC_ALL=C # apt-cache translates the words that are looked for here
check() {
  # Not /lib/modules: Ubuntu's NVIDIA module package leaves a directory "kernel" there.
  k=$(ls /boot/vmlinuz-[0-9]* | sed 's/.*vmlinuz-//' | sort -V | tail -n 1)
  m=$(modinfo -k "$k" -F version nvidia 2>/dev/null) || m=none
  l=$(readlink -f /usr/lib/x86_64-linux-gnu/libnvidia-ml.so.1)
  l=${l##*.so.}
  [ "$m" = "$l" ] || { echo "proxcloud-gpu: kernel $k has NVIDIA module $m, the libraries are $l" >&2; return 1; }
}
# The installed packages whose next version must not come alone, those that a cut-off run left half installed too: the
# kernel's, and the driver's, whose names end in its branch ("-620", "-620-server", "-620-server-open"). A package with a
# full version in its name (one kernel, one firmware) is left out: the held ones need theirs, and an old one must stay
# removable. CUDA, nvidia-settings and the Container Toolkit are like any other package.
set_of() {
  dpkg-query -W -f '${db:Status-Abbrev}${Package}\n' | sed -n 's/^[ih][^nc].//p' |
    grep -E '^linux-(image|headers|modules|virtual|generic)|^(lib)?nvidia-.*-[0-9]+(-server)?(-open)?$' |
    grep -vE '[0-9]+\.[0-9]+\.[0-9]+'
}
# What the archive has. Each fails unless apt-cache answers, with one version: two empty answers are no pair.
one() { [ "$(printf '%s\n' "$1" | grep -c .)" = 1 ] && printf '%s\n' "$1"; }
cand() { # the version of package $1 that apt would install
  said=$(apt-cache policy "$1") && one "$(printf '%s\n' "$said" | sed -nE 's/^  Candidate: ([0-9].*)/\1/p')"
}
brings() { # the driver inside the module package $1 of version $2
  said=$(apt-cache show "$1=$2") &&
    one "$(printf '%s\n' "$said" | sed -nE 's/^Provides:.*nvidia-dkms-[^ ]* \(= ([^)]*)\).*/\1/p' | sort -u)"
}
case "${1:-}" in
  check) check ;;
  hold) apt-mark hold $(set_of) >/dev/null ;;
  unhold) apt-mark unhold $(set_of) >/dev/null ;;
  upgrade)
    apt-get update
    meta=$(set_of | grep '^linux-modules-nvidia-') || true
    libs=$(set_of | grep '^libnvidia-compute-') || true
    [ "$(printf '%s\n' $meta | grep -c .) $(printf '%s\n' $libs | grep -c .)" = '1 1' ] || {
      echo "proxcloud-gpu: expected one linux-modules-nvidia and one libnvidia-compute package, found:" $meta $libs >&2; exit 1; }
    module=$(cand "$meta") && kernel=$(cand linux-image-generic) && new=$(cand "$libs") && driver=$(brings "$meta" "$module") || {
      echo 'apt-cache does not say which kernel, NVIDIA module and libraries there are. Nothing was changed.' >&2; exit 1; }
    # Before anything changes: one kernel version ("+1" marks a module built again), and its module is of the libraries' version.
    [ "${module%%+*}" = "${kernel%%+*}" ] && [ "$driver" = "$new" ] || {
      echo 'Kernel, NVIDIA module and libraries are not published as one set yet. Nothing was changed; run this again later.' >&2
      exit 1; }
    trap 'apt-mark hold $(set_of) >/dev/null' EXIT
    trap 'exit 1' HUP INT TERM
    apt-mark unhold $(set_of) >/dev/null
    apt-get -y -o Dpkg::Options::=--force-confold install --only-upgrade $(set_of)
    check || { echo 'Do not reboot: kernel and driver do not match.' >&2; exit 1; }
    echo 'Kernel and driver are the newest pair that apt knows of. If packages were changed above, reboot, then run nvidia-smi.' ;;
  *) echo "usage: $0 check|hold|unhold|upgrade" >&2; exit 2 ;;
esac
END
chmod 0755 /usr/local/sbin/proxcloud-gpu

# A build VM has no card, so the module cannot load here: compare the files.
proxcloud-gpu check
