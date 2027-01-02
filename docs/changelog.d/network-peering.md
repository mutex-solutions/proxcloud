### Upgrade notes

- **Network connections are off after the upgrade, and no firewall rule changes.** Switch them on for a location only
  after both API replicas run this version.
- **The clean-up script on the Proxmox nodes has a new part.** It ends the connections that are still open when two
  networks are disconnected. At sites of the installer, `make upgrade` updates it on every node that it reaches as
  root and prints the command for the others. Nodes that got the script by hand need the [one-line
  install](https://github.com/mutex-solutions/proxcloud/blob/main/docs/cloud-integration.md#leftover-snat-rules) once
  more.
- **Going back to an older version needs a drain first if customers connected networks.** [Drain every
  location](https://github.com/mutex-solutions/proxcloud/blob/main/docs/cloud-integration.md#going-back-to-an-older-version),
  wait for **Drained** everywhere, then stop both API replicas and [restore the dump from before the
  upgrade](https://github.com/mutex-solutions/proxcloud/blob/main/deploy/charts/proxcloud/README.md#going-back-from-0200) before
  starting 0.19. Without the drain, a rule of a suspended project can stay and admit traffic to a range that a new project gets.

### Added

- **Customers can connect two private networks**, of two projects at one location or of two locations, at no charge.
  On the new **Connections** tab of a network, or through the project API, they ask for a connection, and the other
  side sees both networks' address ranges and accepts exactly those. Servers then reach each other by private address.
  Security groups still decide which ports are open. At the same location, the unchanged default group and the node
  ports of an unchanged Kubernetes worker group are open to the other network at once, which both sides read before
  they agree. Either side ends a connection at any time. While it lasts, the subnets of both networks cannot change. A
  network with its own gateway server cannot be connected.
- **Operators switch this on for each Proxmox location.** A card on the provider's page says why a location cannot do
  it, counts the live connections and ends all of them. Live connections block a change of the tenant pool, isolation
  or default zone, and the deletion of the provider.
- **Operators can join two locations by an encrypted WireGuard tunnel**, so that networks of both can be connected:
  set a gateway at each location, run one command as root on each gateway node, and apply. The portal first compares
  the address ranges of both sites, writes the firewall rules that keep the tunnel closed and reads them back. The
  card shows the live state of every other location and the next step. There is one gateway for each location and no
  failover.
