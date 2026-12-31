### Added

- The operator console has a page [Physical servers](../metal-a.md#operator-console): enrol a server, set its engine login, prepare it, release it from quarantine, follow, detach and return leases, set project limits and get the wire script of a node. The Metal routes answer signed-in operators with `admin:service:manage` under `/api/v1/admin/metal` as well. New are `GET /metal/site` (the site file without the engine login) and `GET /metal/projects` (limits and current rentals).
