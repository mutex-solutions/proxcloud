### Fixed

- **A backup, a restore or a server's delete on Proxmox no longer blocks other servers.** While one of them ran, creates and
  deletes of every other customer on that provider had to wait, and when the API ended in the middle they were blocked until
  an operator repaired the database. Such a block, also one left by an earlier version, now ends at the next sync.
- **A server that ran before a restore, a snapshot rollback or a resize no longer stays off when the API ends in the middle.**
  The next sync starts it, unless the customer used a power action on it meanwhile. A resize that Proxmox refuses starts the
  server again at once.
