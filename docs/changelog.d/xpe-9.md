### Added

- **The clean-up script on the Proxmox nodes also ends open connections when a network peering ends.** Proxmox lets established connections go on after their firewall rule is gone. The script ends those between the two networks of an ended peering and no others. On a site without network peerings it does what it did before.

### Upgrade notes

- **Sites of the installer:** `make upgrade` updates the script on every Proxmox node that it reaches as root, and prints the command for each other node.
- **Docker Compose and Helm sites:** nodes that got the script by hand need the [one-line install](docs/cloud-integration.md#leftover-snat-rules) once more.
