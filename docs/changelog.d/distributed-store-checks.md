### Fixed

- Distributed object storage: the boot-store check also reads the four storage hosts.
- Distributed object storage: an apply waits for a volume that is still being bound instead of failing.
- Distributed object storage: a first install that never reached the store can be removed, with the delete-data
  approval, while no volume exists in either store namespace.
