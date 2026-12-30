### Added

- Add a production readiness gate for managed GitHub runners. The controller can be composed only with independently reviewed site and image evidence; it rechecks live Proxmox placement and network isolation before provisioning. No reviewed site or runner image is shipped with this change, so live execution remains unavailable.
