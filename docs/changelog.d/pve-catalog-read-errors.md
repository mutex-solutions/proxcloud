### Fixed

- Proxmox flavor and public image catalog actions now return `503` when their source cannot be read. A successful read with no matching entries still returns `200` with an empty list.
