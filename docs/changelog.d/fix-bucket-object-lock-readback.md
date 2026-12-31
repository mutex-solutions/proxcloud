### Fixed

- Reading one bucket (`GET /api/v1/project/{id}/cloud/{resourceId}`) now distinguishes a live object-lock readback from a cached value via `data.objectLockReadback` (`live` or `unavailable`). Check `data.objectLockReadback` before trusting `data.objectLockEnabled` for import or replacement planning.
