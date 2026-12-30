## 2026-12-30: Proxmox guest DNS fallback

**What changed**
- The provider validates optional `config.guestDns`. When building a static-IP server or load balancer appliance, `Service.CreateServer` records it as `nameserver` if the clone does not already have one.
- PVE's cloud-init drive, NoCloud seeds, and the server's DNS egress rules read that VM setting. The setup check compares the fallback with blocked networks without probing from the guest.

**Why**
- Node DNS may be unreachable from guest networks. The opt-in lets operators choose reachable resolvers without changing how the nodes, DHCP guests, or existing VMs resolve names.

**Diagrams updated:** none. The code-level paths are in [c4-code.md](c4-code.md#c42-vm-firewall-default-security-group-and-public-ips); there is no new runtime component or trust boundary.
