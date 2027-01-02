### Fixed

- Rolling a server back to a snapshot from before its public address changed brought the old address back. The server could not be reached, and the next sync could release its current address for other servers. A rollback now keeps the server's current network cards and addresses. If they cannot be set back, the server stays stopped and the answer says what to do.
- Restoring a backup could bring back a public address that another server had in the meantime, above all after a failed restore. The portal now checks the address after every restore, before the server can start. If it is no longer allocated to the server, the public network card is taken off, and the server's start-up data is written again for the network it has. Attach the public network again to use the address the server has now, or to get a new one.
- A restored server whose fixed private address is allocated to another server now stays stopped. Before, both had the address and the operator only got an alert. Delete one of the two servers to solve it.
- Attaching or detaching the public network after a restore could leave a server with the start-up CD of the backup, and so with the network settings of that time.
- The services sync no longer allocates a public address to a server whose own address filter does not allow it.
