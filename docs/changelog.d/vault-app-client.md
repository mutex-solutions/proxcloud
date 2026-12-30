### Added

- Added private OpenBao client operations for a read-only app login scoped to one secret. The client checks role, expiry and credential identity before accepting a grant. No listener or application login is enabled by this change.
