### Added

- Node rules and a provider setting for networks whose gateway is the customer's own server. An operator runs
  `installer/playbooks/files/proxcloud-gateway-nodes.sh install` as root on every Proxmox node, and only then ticks
  **Customers may run their own gateway** on the provider's page. The setting is off by default, and the portal cannot check
  the rules on the nodes ([how to install and check them](../cloud-integration.md#networks-with-the-customers-own-gateway)).

### Changed

- Two saves of a Proxmox provider's network settings at the same time no longer overwrite each other: the later one answers
  `409`, and a save of something else, such as a quota, keeps the network as the other save stored it.
