### Added

- Added an off-by-default standalone Compose profile and Helm chart for upstream OpenStack Ironic with a dedicated MariaDB database. The package separates portal, agent and BMC media paths and leaves the existing installer and portal deployments unchanged. It has offline rendering checks only; see [the site package guide](../ironic-packaging.md).
