### Added

- **Bare metal rentals on the bill:** a rented physical server is one `instance` line with `is_bareMetal` true and its machine class as `instance_type`, charged from the verified delivery to the authorized return. It is counted in the project's resources, takes no virtual server quota, and refuses the actions of a virtual server with `409`.
- `GET /api/v1/admin/service/{id}/unpriced-flavors` and **Platform setup** also list the machine classes of the rental site that no enabled public price rule matches.

### Fixed

- The price preview of a server takes a price rule with the filter `is_bareMetal eq false` into account, as the bill does.
