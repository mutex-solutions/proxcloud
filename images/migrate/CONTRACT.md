# Migration tool v1

For the published CD, see the [artifact pin](repair-cd.json) and [download, verification and deployment instructions](../../docs/cloud-integration.md#set-up-the-linux-repair-cd).

Boot the tool CD as `/dev/sr0`, with no NIC, at least two cores and 4 GiB of RAM. Attach only the copied disks, as `virtio0` through `virtio15` in source order, and use the intended firmware. For Windows attach the publisher's [pinned driver ISO](virtio-win.json) as `/dev/sr1`. The tool verifies the whole CD before use. It does not supply the drivers.

Use guest-exec with three arguments, **not a shell**: `/usr/local/bin/pc-migrate`, `inspect` or `repair`, and one UTF-8 JSON object (4,096 bytes at most). Read one JSON object on stdout (65,536 bytes including LF at most). No extra or duplicate keys. Ignore stderr. See [inspect input](samples/inspect.in.json), [output](samples/inspect.out.json), [repair input](samples/repair.in.json), [output](samples/repair.out.json) and [error](samples/error.json).

- Both requests: `version` integer 1, `disks` integer 1–16. The count must match the attached contiguous virtio disks. Indices start at zero.
- `inspect` is read-only. Exit 0 returns `version`, `os` (`linux` or `windows`), `bootDisk` (index or null if ambiguous), `clean`, `cloudInit` and `agentInstalled` (booleans), and `nics` (0–16 objects: `name` and `addresses`). Names use 1–15 ASCII letters, digits, `_`, `.` or `-`, starting with a letter or digit. Windows uses `net` plus the index for a missing or unrepresentable name. Addresses are up to 16 static IPv4 strings per NIC. Empty means unknown or dynamic, never proof of an address. Stop for attention unless `clean` is true and `bootDisk` is 0.
- `repair` rechecks the disks and requires `os` from inspection and `network`: `mac` (lowercase unicast, colon separated), `address`, `gateway`, `prefix` (integer 1–30) and `dns` (0–3 addresses). Use IPv4, one fixed address, same subnet for gateway, even when keeping an address. Exit 0 returns `version`, `os` and `agent`: `installed`, `firstBoot` (needs guest package sources) or `absent`. Shut down, then configure the final VM with the same disk order and MAC. Do not trial-boot it.

Errors return only `version` and `error`. The codes are fixed and contain no guest data.

- Exit 2: `request`.
- Exit 3: `disks`, `unsupported`, `unsafe`, `dirty`, `boot`, `network` or `drivers`.
- Exit 4: `inspect`, `convert`, `repair`, `verify` (also used by older CDs), or the check that failed:
  - `verify-os`, `verify-boot`, `verify-write`: system type, boot disk or file readback.
  - `verify-grub`, `verify-default`, `verify-menu`: GRUB configuration, default selection or boot entry.
  - `verify-initrd`, `verify-list`, `verify-kernel`: selected initramfs, its listing or the matching kernel.
  - `verify-blk`, `verify-net`, `verify-pci`: virtio block, network or PCI driver. A driver missing from the initramfs must be built into the selected kernel.

Never accept a truncated, mismatched or malformed reply. A missing or invalid answer means unknown outcome. After a failed or uncertain repair discard the copy; never retry on those disks. Windows needs a real repaired boot and reboot before enabling it for customers.
