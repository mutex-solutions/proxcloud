### Added

- Managed Vault: `vault/continue` now starts all three voters of an installation prepared with `replicas: 3`, one after the other. The next one starts only when the active voter counts the one before as healthy and its own disk is there, on a Proxmox host without another voter. Enrollment and publication follow when all three are recorded. `vault/abandon` takes back such an installation too.
- `GET …/vault/voters` shows each voter with its machine and Proxmox host, which one is active and whether it has caught up.
- `POST …/vault/voters/restart` brings three voters to a new Vault chart after an Apply: a fresh snapshot, then one standby at a time, the active one last after it has handed over its role. It never restarts a voter while another one is not healthy or a drain takes one, and it takes a new snapshot when the store lost the recorded copy.

### Fixed

- The Vault chart no longer blocks the drain of a system machine while fewer than three voters are installed.
- A change of only the voter's server configuration in the Vault chart now counts as a change of the voter. Before, the platform recorded the new chart while the voter still ran the old configuration.
