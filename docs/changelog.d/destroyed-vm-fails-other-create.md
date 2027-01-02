### Fixed

- A server create no longer fails because another server of the site is destroyed at the same moment. The same holds for the
  checks of free GPUs, of the firewall, of who uses a network or a security group, and for the move of a cluster's volumes.
- When the addresses of the other servers cannot be read for a moment, a create is tried again after 30 seconds, up to 10
  times, and does not end in `ERROR` at the first try. When the portal's Proxmox token may not read a server that it sees,
  the create still fails, and the API's log names the VM and the missing right.
- **Chart:** a console pod that stops serves for 5 more seconds, so that an upgrade or a restart gives no 502 or 504.
- **Docker Compose:** the first request to an API replica that just died fails after 5 seconds and not after 30. The next
  `proxcloud-up.sh upgrade` replaces the Traefik container once.
- The services sync no longer writes a duplicate key error to PostgreSQL's log for each Proxmox task that it sees again.
