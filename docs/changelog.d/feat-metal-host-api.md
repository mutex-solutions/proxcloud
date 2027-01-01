### Added

- Operators can enrol, install, join, test, and open new Proxmox nodes through either [Metal operator API](../api.md#new-proxmox-servers). Accepted changes are audited, and maintenance-disabled sites expose only reads for new nodes.

Upgrade notes: The host routes are off without a `hosts` section in the Metal site file. Before starting an older version, open or cancel any server in progress and [remove that section](../metal-hosts.md#before-you-go-back-to-an-older-version). A site file without `wire` is not valid without it.
