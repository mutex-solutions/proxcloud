### Added

- **Networks behind the customer's own gateway server.** On a Proxmox provider that allows it, a customer can make a private
  network whose router and firewall is a server of their own, such as OPNsense or pfSense, installed from an ISO. The other
  servers of the network use it as default route and DNS server. The console guides through the network, the server, its
  public address and the installation ([guide](../../web/client/src/docs/content/guides/networks.md#own-gateway),
  [API](../api.md#networks-with-your-own-gateway-server)). The portal checks and repairs the gateway's firewall rules before
  each start, also after a restore or a rollback. Such a network has one IPv4 subnet and no platform SNAT or DHCP; load
  balancers, managed Kubernetes, runners and imported servers cannot use it.
- **For operators:** the offer is off by default. Before you switch it on, complete the upgrade until all old API pods have
  ended, and run `installer/playbooks/files/proxcloud-gateway-nodes.sh install` as root on **every** Proxmox node, and later
  on each node that joins. Then tick **Customers may run their own gateway** on the provider's page. It needs an EVPN default
  zone with shared isolation, ISO installs and a public network with a working IPv4 gateway. The portal cannot check the rules
  on the nodes ([how to install and check them](../cloud-integration.md#networks-with-the-customers-own-gateway)). Accepted
  risk: such a gateway can fill its node's shared table of connections, as any other server can.
- The API level is 10. A client that sends `data.gatewayMode` or `data.gateway` checks `X-Proxcloud-Api-Level` first: an older
  API ignores the fields and makes an ordinary network or server.

### Changed

- Two saves of a Proxmox provider's network settings at the same time no longer overwrite each other: the later one answers
  `409`, and a save of something else, such as a quota, keeps the network as the other save stored it.

### Fixed

- Saving the connection of a Proxmox provider sends only the connection fields that were edited. Before, a save of another
  setting could count as a new connection and switch ISO installs off.
