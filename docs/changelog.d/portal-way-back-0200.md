### Fixed

- Docker Compose: `proxcloud-up.sh upgrade` refuses a release older than v0.20.0 once the database has been changed by v0.20.0 or later. The older API did not start on it.
- Docker Compose: the upgrade warning names the work that really holds the stop. From v0.20.0 on that is an image import from a URL, not a rebuild, a server image or a load balancer create.

### Upgrade notes

- **Back up the portal database and check the backup before you upgrade to 0.20.0.** After the first start of the 0.20.0 API, an older API does not start. To go back, restore that backup and then deploy the old version ([Kubernetes and installer sites](deploy/charts/proxcloud/README.md#going-back-from-0200), [Docker Compose](deploy/compose/README.md#upgrade)). `make upgrade` takes no backup; `proxcloud-up.sh upgrade` does.
