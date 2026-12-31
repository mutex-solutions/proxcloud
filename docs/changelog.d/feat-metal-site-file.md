### Added

- Operators can describe a location for physical servers in one [site file](../metal-a.md#site-file-wire-and-engine): the wire bridge and MTU, and the Ironic engine with its address, CA and login. The portal then talks to the engine over HTTPS and needs no gateway of the operator's own. A missing or wrong field is named at the start.
- With a site file, a physical server gets a network address only on a Proxmox node that an operator [qualified](../metal-a.md#qualify-a-node). A changed provider, wire setting, wire bridge or Proxmox package version, or a restart of the node, ends the qualification until the operator tests again.
