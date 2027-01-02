### Fixed

- An app installation that resumes after a project suspension no longer orders a replacement server where new servers are no longer offered.
- If an earlier rollback left an older address on a server's public card, detaching the public network now also releases the address allocated to the server.
- A slow replacement of a named sandbox snapshot no longer blocks starts from the previous ready image beyond 60 seconds. A replacement that never gets a worker fails after 16 minutes so you can try again.
- The admin console can now save a new Proxmox address with the customer ISO and seed inventory token secrets, or a new sandbox registry host with the mirror password. Installer stage 60 now shows the portal's reason for refusing a provider update.
