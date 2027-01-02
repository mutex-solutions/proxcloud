### Fixed

- Attaching a public network to a running server no longer rewrites the address filter of its private card. An attach that was cut off there left the private card unable to open new connections, or let it use other addresses of the subnet. The services sync now repairs a filter that an earlier attach left missing, empty or too wide.
- Deleting a network or a subnet no longer takes the access between the project's other networks away while the delete runs. Before, a delete that failed left them without routing, DNS and DHCP until the next sync, or for as long as a node with one of the project's servers was down.
- When Proxmox refuses a network change because its SDN lock is held, customers read that network changes are paused. The API log has an error with `alert=network_changes_paused` and the command that ends a lock left by an interrupted runner preparation.
- With a zone per project, a new network made right after an interrupted delete of the project's last network no longer pauses network changes for the whole site.
