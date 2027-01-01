### Added

- The base for one-click apps on Proxmox: the portal can bring an app's files, settings and secrets into the server made
  for it, run its scripts there, and close the server's outbound traffic except for DNS, the internet without private
  and management networks and without TCP port 25, and what the app needs. Every command and the server's deletion are
  held to the VM's SMBIOS UUID. Nothing uses it yet: no app is offered (`internal/cloud/pve/appguest.go`,
  `internal/cloud/pve/appfw.go`, [security model](../security-model.md#what-separates-projects)).
