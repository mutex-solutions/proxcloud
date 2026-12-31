### Fixed

- The installer retains portal database backup settings across upgrades and installs Barman Cloud on the management cluster when backups are enabled.
- `make mgmt-scale` can replace one lost HA management server by joining an empty server to two healthy survivors, without disabling HA.
