### Added

- Operators can turn a new physical server into a Proxmox node in the console: **System > Physical servers > New nodes** has the form, the disks that the check found, the one approval with the typed serial, the progress, and the reason when a server stops. The [guide](../metal-hosts.md) leads from the setup to an open node. The tab is there only with a `hosts` section in the site file.

### Fixed

- The form for the engine login of a physical server keeps spaces at the beginning or end of the password. After a refused request it asks for the password again and no longer holds the one that was sent.
