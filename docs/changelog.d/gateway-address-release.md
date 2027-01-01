### Fixed

- Deleting a server while Proxmox did not answer one request, or while another firewall change was running, could leave
  its private address allocated for ever. A network with its own gateway server could then get no new gateway: every
  create answered `This network already has a gateway server`. The address is now marked when the server is destroyed.
  If it cannot be freed at once, the minute sample tries again, and so does the next create of a gateway server. The
  same applies to a server whose create failed and to an unfinished server that the sync removes. Until then the address
  is given to nobody, a new server with the same number does not take it over, and a public one is no longer billed.
- When an ISO file could not be taken off the record of a deleted server, the server's addresses were not freed. They are
  now freed independently of it.
