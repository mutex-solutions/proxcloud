### Fixed

- **Switching a subnet's outbound internet off now takes effect.** The console said No, but the subnet's servers still reached the internet, because Proxmox leaves its NAT rule on the nodes. The rule of a deleted network stayed too, so a later network on the same range had a way out even without outbound internet. A small script on the Proxmox nodes now removes these rules and ends the connections that used them, within a minute.

### Upgrade notes

- **Sites of the installer:** `make upgrade` puts the script on every Proxmox node that it reaches as root, and prints the command for each other node.
- **Docker Compose and Helm sites:** run the one-line install once for each Proxmox node ([leftover SNAT rules](docs/cloud-integration.md#leftover-snat-rules)). Without it, outbound internet that is switched off stays on.
- **Subnets that were switched off before the upgrade lose their way out** at the first run of the script, as the console has shown them.
- **NAT rules of your own** for a subnet inside the project network range need a comment (`-m comment --comment ...`) if they have no other option than source, outgoing interface and target. The script cannot tell them from Proxmox's rules and removes them.
