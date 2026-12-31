### Fixed

- **Vault runs on OpenBao's image without a shell** (`openbao-distroless`, the same version 2.7.4). The default image has a known
  vulnerability of high severity in BusyBox (CVE-2026-124747), and no newer build of it exists. `kubectl exec` into the server
  offers only the program `bao`.
- **The Ironic package uses Metal3's release 40.0** (Ironic 40.0.1.dev1). The newest build of 39.0 keeps Python libraries with one critical and
  fifteen high findings that have a fix; 40.0 has one of high severity left, in a build tool that does not run. The database
  schema is the same in both.
- **A new PostgreSQL database no longer starts on Debian 11, which is out of support.** Where the operator's own provider pins a
  database chart before 0.6.0, creating one now answers `409` and says what to change. Existing databases and restores keep
  their image. On a site of the installer, `make services` and then `make upgrade` move the provider that the installer registered to
  the chart of this release.
