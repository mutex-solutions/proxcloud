### Upgrade notes

- **Load balancer appliances made before this release keep `dhcp: 1` in their VM firewall options** (#751). No pass of
  the API writes these options again; a new appliance (a new balancer, an appliance of `REPLACE_APPLIANCES`) gets
  `dhcp: 0`. To set it on an existing one, run on a Proxmox node, for each VM with a tag `pc-lb-<id>`:
  `pvesh set /nodes/<node>/qemu/<vmid>/firewall/options --dhcp 0`. The appliance keeps serving: its addresses are
  fixed.

### Security

- **Load balancer: an appliance takes no DHCP** (#751, `internal/cloud/pve/firewallsvc.go`). Both NICs of an
  appliance have addresses the platform assigns: a tenant network with DHCP is refused for a load balancer, and the
  public NIC has a fixed address or, in a pair, the VIPs keepalived adds. Its VM firewall options now say `dhcp: 0`
  instead of `dhcp: 1`, and its ip filter sets hold no `0.0.0.0`. `SecureVM` reads the VM's tag, so every path that
  secures a VM writes the same options. A server's options do not change.

  *Test.* `TestCreateServerApplianceTakesNoDHCP`: on a fake Proxmox, a create for a load balancer writes `dhcp=0` and
  no `0.0.0.0`, a server's create on the same network `dhcp=1` and `0.0.0.0`. Not verified on a lab.
