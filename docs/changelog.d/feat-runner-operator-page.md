### Added

- The admin console has a page **System > GitHub runners**. It shows which providers are admitted and until when a trial runs, prepares the runner network, checks a site and lists what is missing in the order to fix it, and gives the site file and its commitment to copy. It also shows the pools of all projects with their VMs, waiting jobs, failed boots and the reason of an automatic drain ([how](docs/github-runners.md#the-operator-page)).
- **System > Integrations** registers a GitHub App for builds, coding agents or runners. Until now this needed the API, or the managed-services page for builds.
- `GET /api/v1/admin/runners/fleet` also returns `bootFailures` and `drainReason` of each pool.
