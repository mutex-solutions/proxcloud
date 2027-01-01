### Fixed

- **Installer: a run that was interrupted can be repeated.**
  - With `images.build: true`, a run that ended after the images and before the chart was pushed left every later run without the chart. Stage 35 now looks for the chart, which it pushes last.
  - Stage 50 installs the Cluster API providers that are missing on the management and the services cluster. Before, the core provider alone counted as a complete installation. It then waits for the controller of every provider, also of one that was there, and stops at one that does not run or is scaled to zero. The Proxmox provider gets its image and memory before that wait, which may be what it needs to start.
  - `make rustfs-upgrade` downloads and checks the new version before it stops RustFS. Repeated with the same version, it keeps the snapshot from before the upgrade, so `make rustfs-rollback` still goes back to the old version. It compares the whole version: from a release candidate such as `1.0.4-rc.1` to `1.0.4` it reported success and changed nothing. `make install` compares the same way.
  - Two runs of `make rustfs-upgrade` or `make rustfs-rollback` no longer overlap: the second could replace the snapshot from before the upgrade with one of the new version. A second run of the same site directory waits; one from another installer host is refused.
- **Installer: a console that does not start fails stage 40**, also with `mgmt.ha: "off"`. Before, only Keycloak's rollout counted there.
- **Installer: `images.build: true` with three management servers is refused** at the start. Only one of the servers could pull the images.

### Upgrade notes

- **Installer, three management servers with `images.build: true`:** set `proxcloud.images.build: false` and use a published release that is not older than what runs. `make upgrade`, `make services` and `make mgmt-scale` stop before they change anything until you do.
