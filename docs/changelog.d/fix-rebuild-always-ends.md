### Fixed

- A Proxmox server rebuild ends when the server cannot start any more, for example because its host has no memory left. Before, the server stayed in `REBUILD` for ever, and stop and delete answered `409`. Now the old boot disk is back, the new one is removed, and the server's page says that it did not start.
- A rebuild from an image that starts with UEFI is refused with `409` on a server that starts with BIOS. Before, the old boot disk was deleted although the server could not boot the new one.
- The rebuild dialog, the guide and the API document say that a rebuild starts the server, also one that was stopped.
