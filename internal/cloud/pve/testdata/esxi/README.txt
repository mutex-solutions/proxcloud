Recorded on 2026-12-28 from a standalone lab host running ESXi 8.0.3
(build 25926933, evaluation). Proxmox VE ran pve-manager 9.3.1,
libpve-storage-perl 9.1.26 and pve-esxi-import-tools 1.0.1.

responses.json wraps the complete Proxmox API replies: GET
/api2/json/nodes/<node>/storage/source/content?content=import for inventory,
and GET /api2/json/nodes/<node>/storage/source/import-metadata?volume=<VMX path>
for metadata. The query takes the path without the source: prefix. No response
fields or values were changed.

content lists both lab VMs. off and bios are powered-off EFI and BIOS VMs;
running and suspended are the BIOS VM after the manifest refreshed, and both
report guest-is-running. child is the BIOS VM with a snapshot. missing is the
inventory after unregistering the EFI VM; missing-meta is the still-readable
VMX metadata with no disk sizes and guest-is-running. same-name lists only
one of two identically named VMs in one datacenter. The hidden VM's metadata
warned guest-is-running even though it was off, but that reply was not saved.
The test uses the earlier BIOS off reply so even stale off metadata cannot
validate a VM missing from inventory. Both never-started replies lack smbios1
because VMware had not set uuid.bios.

Six seconds after power-on, list followed by metadata still reported off.
The request at 41 seconds refreshed the manifest and returned guest-is-running.
Proxmox refreshes on a request after the manifest is older than 30 seconds.

No vCenter, second datacenter, or full disk copy was recorded. Tests exercise
multiple datacenters and additional error cases with made-up copies, not by
editing the recorded replies.
