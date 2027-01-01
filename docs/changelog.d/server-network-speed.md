### Added

- Operators can set `networkMbps` on a Proxmox flavor. New servers, imports, public cards and load balancers use that limit on each card in each direction. Resizing applies the new flavor's limit. Flavor lists show the offered speed and server rows show the speed in force. Flavors with no setting leave manual rates alone. The Terraform provider and CLI have not been verified for speed display.
