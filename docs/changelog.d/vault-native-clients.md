### Added

- The workload endpoint of Managed Vault serves the `bao` command line with the short token of a person: login, reading, listing and version history of secrets, token lookup, capabilities and revocation. An application login still reads only its one path. Everything else answers `404`.

### Fixed

- The OpenBao Agent and command line can use the workload endpoint. It refused their namespace header, which ends with a slash, and their login, which is a `PUT` without a content type, and it did not answer the mount lookup or name the state of a secret version.
