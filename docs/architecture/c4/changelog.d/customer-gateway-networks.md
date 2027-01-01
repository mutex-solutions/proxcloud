## 2026-12-31: Customer gateway networks in shared EVPN

An opt-in Proxmox provider can create an `xfw` VNet with one IPv4 subnet. Proxmox gets no gateway address, SNAT or DHCP range. The VNet name identifies the mode across syncs and restores. The subnet reader supplies the first host to the address allocator and to clients as their route and DNS server. Project ownership, quota, isolation reconciliation and teardown use the existing network paths.
