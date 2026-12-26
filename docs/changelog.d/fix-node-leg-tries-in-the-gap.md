### Upgrade notes

- **Node leg on a node with a wider source NAT rule of your own: run the node leg command again, with the address empty.** The
  update changes nothing on a node: a site that does nothing keeps its leg and works as before. Without such a rule there is
  nothing to do. The command keeps the address, closes the path at no moment, and says so when the package `nftables` is missing.
  Take the undo from the new [managed-services.md](docs/managed-services.md) afterwards: it removes a leg of either form, and
  the one of v0.17 stops at the new file and changes nothing.

### Fixed

- **A tenant's connection to the platform no longer fails when it is opened in the middle of a network reload on such a node**
  (#1167, `internal/cloud/pve/legscript.go`). The hook of another interface put its wider rule first at every reload, and until the
  leg's rule was first again, new connections went out with the wrong source and never opened. The leg now has a NAT chain of its own (nftables
  table `ip proxcloud_leg`), which the kernel asks before every rule of iptables and which a reload leaves in place. In 40 reloads
  93 of 2,169 connections failed before and 0 of 2,259 do now. A NAT rule that a service adds later no longer cuts tenants off
  either. On a node without such a rule no connection failed before.
