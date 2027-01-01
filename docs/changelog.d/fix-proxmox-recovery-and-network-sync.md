### Fixed

- Stops no longer report success while an automatic start is still in progress, including when HA has accepted the start but the VM is not yet running. If Proxmox returns a server error to the restart, the next sync checks the VM and retries if needed.
- Restore recovery settles confirmed volumes even if firewall repair needs a retry or Proxmox does not answer right after the restore. It restores the previous security groups without moving retained groups ahead of standalone rules, and prevents protection tags in an old backup from restarting a stopped server. A successful stop cancels the restart without losing saved rules.
- An interrupted restore no longer leaves a server with the outbound policy of the backup when the customer stops it or it was off before.
- Restoring again after a restore that lost the disks gives the server the security groups it had before the first attempt, not those of the backup.
- Protection no longer starts a stopped server when it puts it under HA.
- A disk brought back from a backup gets its volume row and backup data date even if the Proxmox VM list briefly lags.
- A long Proxmox volume copy no longer holds up verified network updates or isolation repairs at its location or the project's other locations. Operations still open after three hours raise an operator alert.
- A project can add up to 128 subnets per Proxmox cluster across all its networks. At the limit, new subnets are refused before any change is staged, and existing networks are left in place.
- Creating an SSH key under an existing account key name returns a conflict instead of replacing the public key, including across locations.
