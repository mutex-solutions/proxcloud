### Added

- `GET /admin-api/v1/metal/wire-script?node=&port=` gives operators the command that [sets up a Proxmox node for physical servers](../metal-a.md#set-up-the-wire-on-a-node): the wire bridge of the site file, the rule that keeps its frames out of connection tracking, and a check at boot, at every network reload and every 15 seconds that closes the wire when the rule cannot be loaded. The guide has the switch rules and the undo.
