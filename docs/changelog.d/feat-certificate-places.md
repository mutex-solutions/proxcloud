### Upgrade notes

- **A site that updates and does nothing sees no reload and no start of a load balancer from this.** The new job looks
  only for certificates that came or were replaced since the update. It runs with the job scheduler off too, as one of
  the [maintenance jobs](docs/jobs-scheduling.md#maintenance-jobs), and charges nothing.
- **A load balancer VM that you stopped by hand on Proxmox is started again** when a certificate of it that was added or
  replaced since the update is still missing there, except in a project that is not active. To keep one off, turn the
  maintenance jobs off.
- **Restore an older copy of the database with the maintenance jobs off** (`--no-maintenance`). A copy taken while a load
  balancer still waited for a new certificate makes the job bring the certificate of then, also over a newer one that came
  after the copy ([Restore](deploy/compose/README.md#restore)). A copy from before 0.18 does not.

### Added

- **A replaced certificate reaches every load balancer that uses it, also when the portal stops in between or an
  appliance is off for longer.** After its tries of the first two minutes the portal goes on every five minutes until
  each appliance was seen with the new certificate, with the job scheduler off too (each replica of the API counts the
  five minutes for itself). A load balancer that has it gets no call, and one of a suspended project gets it after the project is active again
  (`internal/platform/project/cloud_cert_places.go`, [docs/jobs-scheduling.md](docs/jobs-scheduling.md)).
- The base for certificates in other places than load balancers, such as an app on a server: a place is asked until it
  was seen with the content of now, a certificate cannot be deleted while a place uses it, new content has to be valid
  for the names a place is served under, and the deletion of a project takes certificates away first. **Nothing uses
  it yet**, and no private key leaves the platform through it. With it the module `github.com/mholt/acmez/v3` gets into
  the API; no certificate is ordered yet.

### Fixed

- Two uploads at the same moment no longer get a project past its 50 certificates, nor two certificates of one name.
