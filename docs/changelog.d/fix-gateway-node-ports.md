### Upgrade notes

- **The first provider sync after the upgrade changes the firewall rules of every project with a network.** Nothing
  restarts, and connections that are open stay open. If servers use another service of the Proxmox node on their
  gateway address, such as NTP, allow it before the upgrade: add an `IN ACCEPT` for the tenant range and that one port
  to the firewall of each node, whose rules come before the datacenter's. The project's new rules go to the top of the
  datacenter list, so a rule made by hand there that blocks DNS, DHCP or ping on a gateway stops working: move it to
  the firewall of each node too. With several API replicas the rules are final once all of them run this version and one
  provider sync has passed.
  The job scheduler is off after a new installation: start the sync there with
  `POST /api/v1/admin/job/external-service/sync`.

### Security

- **On its own gateway address a project now reaches only DNS, DHCP and ping.** In a simple zone that address belongs
  to the Proxmox node, and the cluster firewall accepted every port there, ssh and the Proxmox API included.
  Traffic between the project's own servers and to the internet does not change. The rules reach existing projects
  with the next provider sync.
