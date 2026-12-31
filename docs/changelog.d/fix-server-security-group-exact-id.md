### Fixed

- Putting a security group on a Proxmox server, or taking it off, by its ID no longer picks another group of the project whose display name looks like that ID. A group that is gone from Proxmox answers `400`. A server create that names a group by its ID follows the same rule.
- An installer that builds the images from its checkout now also rebuilds the API image when only a file of `images/` changed, and no longer stamps such an image as the unmodified release.
- The operator documents list the `spec.sandbox.functions.builds` settings and the four environment variables of function builds from GitHub.
