### Fixed

- **VM image export: Debian templates pass the layout check** (`images/vm_sanitize.py`,
  `images/vm_export/inspect_os.py`, `images/vm_export/inventory.py`). The first exports of `debian-13`, `debian-12` and
  `debian-13-desktop` all stopped at the read-only inventory with `layout_refused`. Debian's cloud images (genericcloud,
  and `generic` for the desktop) name both the root and the ESP in `/etc/fstab` by `PARTUUID=`, which libguestfs 1.48
  (the export tool image) does not resolve: its mountpoints held only `/`, so the vfat ESP `sda15` looked like an
  unmounted partition that is not BIOS boot, and the check refused it. When the ESP is missing from what libguestfs
  reports on a Debian or Ubuntu image, the check now mounts the ext4 root read-only, reads `/etc/fstab` (a regular
  file, no link) and resolves its `PARTUUID=` rows against the GPT partition GUIDs of `/dev/sda`. Every row must name
  exactly one partition, a mountpoint may appear once, a row may not contradict a mount libguestfs found, and the
  result is held to the same rules as before (`/`, `/boot`, `/boot/efi` only; ext4, the ESP vfat; every other
  partition BIOS boot). A failed inventory now prints the gated refusal record on its result line: device names,
  filesystem types, the mountpoints libguestfs resolved and the source line of the check that refused, never file
  contents. *Test.* The vendor images build.py pins, grown to the template disk with a default user and build
  leftovers added, were inventoried read-only in the pinned tool image: refused at `vm_sanitize.py` line 289 before,
  accepted (`/` and `/boot/efi`, `sanitize_eligible`) after, for all three; the offline sanitizer then ran end to end
  on each. A fixture with the real Debian layout, the refusals (unknown or duplicate PARTUUID, a root PARTUUID that is
  not the inspected root, the ESP twice, an extra mountpoint, no fstab, fstab a link, a non-vfat ESP) and the printed
  refusal are unit tests.
