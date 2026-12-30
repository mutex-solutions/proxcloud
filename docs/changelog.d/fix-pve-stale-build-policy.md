### Fixed

- A Proxmox sync now removes the outbound policy record of a swept, unfinished build when the build's identity
  is known. Stale-policy cleanup matches the project's VM UUID as well as the VM number, so it preserves the
  replacement VM's policy when Proxmox reuses the number (refs #721, #709).
