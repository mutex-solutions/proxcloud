### Added

- Existing Proxmox servers follow a changed `networkMbps` of their flavor with the provider sync, normally within about 15 minutes and without a restart. A rate changed by hand in Proxmox is put right, and a restored or rolled-back server gets the current rate before it starts. `GET /admin/flavors` shows how many servers of a flavor still differ. Servers of flavors without a setting are left alone.
