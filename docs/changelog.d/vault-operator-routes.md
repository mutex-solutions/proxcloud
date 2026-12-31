### Added

- Managed Vault: the operator can now take an enrolled Vault to publication. `GET …/vault` shows the phase, what it needs next, the backup, the recovery kit and the last export. `vault/custody` downloads the recovery kit, encrypted to an OpenPGP key of the operator, and `vault/custody/confirm` takes the challenge inside it. `vault/snapshot` takes a snapshot now, and `vault/export` streams the last verified snapshot, still sealed, with its SHA-256. The Check has a row `vault`. The portal log now says why a step of `vault/continue` failed while it enrolls the voter.
