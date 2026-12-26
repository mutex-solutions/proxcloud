#!/bin/bash
# Run on a hosted Linux runner. The scanned image is the sole source of the ISO.
set -euo pipefail
image=${1:?local tool image}
out=$(realpath "${2:?empty output directory}")
source=$(dirname "$(realpath "$0")")
docker build --pull --platform linux/amd64 -t "$image" -f "$source/Containerfile" "$source"
container=$(docker create "$image")
trap 'docker rm "$container" >/dev/null' EXIT
# Export instead of copying a running system with /dev, host mounts or a resolver.
docker export "$container" | docker run --rm --network none -i -v "$out:/out" "$image" bash -euc '
    mkdir -p /rootfs /iso/boot/grub /iso/live
    tar -xf - -C /rootfs
    mkdir -p /rootfs/{dev,proc,sys,run,tmp}
    rm -f /rootfs/.dockerenv /rootfs/etc/{hostname,hosts,resolv.conf}
    test -s /rootfs/usr/share/virt-tools/rhsrvany.exe
    test -s /rootfs/usr/share/virt-tools/pnp_wait.exe
    cp /rootfs/boot/vmlinuz-* /iso/boot/vmlinuz
    cp /rootfs/boot/initrd.img-* /iso/boot/initrd.img
    cat > /iso/boot/grub/grub.cfg <<"EOF"
set timeout=0
menuentry "Migration tool" {
    linux /boot/vmlinuz boot=pc-live ro noresume systemd.gpt_auto=0 systemd.swap=0 console=ttyS0,115200n8 panic=15
    initrd /boot/initrd.img
}
EOF
    mksquashfs /rootfs /iso/live/system.squashfs -noappend -no-progress -comp zstd -processors 2
    grub-mkrescue -o /out/pc-migrate.iso /iso
'
# Map each binary to its exact Debian source, including epochs and binNMUs.
docker run --rm --network none "$image" dpkg-query -W \
    -f='${binary:Package}\t${Version}\t${source:Package}\t${source:Version}\n' |
    awk -F '\t' 'NF != 4 || !$3 || !$4 { exit 1 } {print $0 "\thttps://snapshot.debian.org/package/" $3 "/" $4 "/"}' > "$out/packages.tsv"
