### Fixed

- **Proxmox seed cleanup no longer waits for backups or restores.** A scheduled pass skips a busy provider and writes a durable claim only when it is ready to remove or empty a seed CD. The ownership and one-day reference checks still apply. Once cleanup is claimed, a lost lock connection does not prevent recording a successful removal.
