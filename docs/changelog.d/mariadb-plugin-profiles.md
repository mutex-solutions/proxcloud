### Added

- Manage MariaDB startup plugins across all instances on database chart `0.8.0`. Enable or remove the bundled `locales`, `metadata_lock_info` and `query_response_time` profiles on the pinned MariaDB `11.8.10` amd64 image. The project API reports verification on every instance, and matching physical restores keep the source profile.
