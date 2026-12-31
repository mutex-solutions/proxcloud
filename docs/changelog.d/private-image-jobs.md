### Changed

- Creating a private Proxmox image from a server now returns `202 Accepted` with a pending image. The build survives an API restart. Poll the same resource ID until the image is active or shows an error. Pending and failed images are not offered for server creation or rebuild. URL imports still return the completed image.
