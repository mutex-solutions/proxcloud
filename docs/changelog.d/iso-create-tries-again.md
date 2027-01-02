### Fixed

- **A server or a customer gateway from an ISO is built again after a short Proxmox failure.** When Proxmox could not be read
  for a moment and the unfinished VM was already removed, the next tries never built the server. The create ended after about
  5 minutes with "The platform cannot tell whether this server was made", its quota stayed held for up to 24 hours, and its
  ISO could not be deleted. Now the next try builds the server. If the last try fails as well, the quota and the ISO are free at once.
- A server create is also tried again when Proxmox stops answering both the address check and the removal of the unfinished VM.
  The API's log names both reasons.
- A create that ends after its last try with its VM removed says that the server could not be created, not that the platform
  cannot tell.
