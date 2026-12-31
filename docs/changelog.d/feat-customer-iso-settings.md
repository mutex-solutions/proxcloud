### Added

- The **Storage** tab of a Proxmox provider in the admin console has the customer ISO settings: storage, staging budget, limits, sources and hardware profiles. **Check ISO setup** names what each node, the staging volume and each source still lack, and lists files on the ISO storage that no import record names. The offer is a switch under **New resources** and asks for the hosting licence confirmation.
- The installer makes a separate directory storage for customer ISOs, with its permissions, when the site sets `customer_iso.storage`. It never changes an existing storage and does not turn the offer on.

### Fixed

- A separate seed inventory token may keep its audit right on the customer ISO storage. The customer ISO check used to demand that it had none, which stopped the cleanup of server seeds.
