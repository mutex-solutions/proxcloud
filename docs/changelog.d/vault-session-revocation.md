### Added

- Vault administrators can list native sessions and revoke one token without disabling its application login. The console shows when cleanup is still pending.

### Fixed

- Vault maintenance resumes interrupted application login changes without reissuing credentials. It retries blocked sessions and logins every minute, including cleanup after a lost role deletion response or an issuance that stopped before its handles were saved, and leaves conflicting ownership or journal records untouched.
