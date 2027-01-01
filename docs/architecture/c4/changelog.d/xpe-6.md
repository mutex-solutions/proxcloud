## 2026-12-31: Tunnel between two locations

**What changed:** The new component `internal/cloud/peertunnel` joins two Proxmox clusters by a WireGuard fabric between one gateway node of each. It reads the fabric, the handshakes and the firewall rules live, writes the closing rules under the SDN lock and the lock of provider saves, and makes the root command and the apply of the operator. The peering job repairs the rules before it checks peerings, and marks those without a working tunnel `tunnel_down`. Rules are taken away in an order that a gateway command running at the same moment can see: first the UDP ACCEPT, then a look at the fabric, then the DROPs. The command saves a location, looks for these rules, and only then makes it a peer.

**Why:** Networks of two locations need an encrypted path that stays closed to everything that no customer connected. The API token gets no right to change nodes: an operator runs the command.
