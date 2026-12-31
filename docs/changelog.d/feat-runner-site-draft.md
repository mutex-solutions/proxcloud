### Added

- An operator can have the portal write the private record of a GitHub runner site: `POST /api/v1/admin/runners/site-draft` reads everything that the record binds from the site and returns the record with its commitment, or every failed check with its remedy. Until now nobody could compute the fingerprints that admission asks for ([how](docs/github-runners.md#draft-the-site-record)).
- `deploy/compose/compose.runners.yaml` gives a Compose install the settings and files of GitHub runner pools, and `docs/github-runners.md` has the way from an empty site to the first job, the renewal and the way back, with an example for Helm.

### Changed

- Runner preparation and the site draft name the Proxmox network object, node address or firewall setting that stopped them, where they gave one general message.
