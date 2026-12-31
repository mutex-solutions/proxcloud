### Fixed

- Managed Vault: `vault/continue` restarts the voter only after its first start has written its last entry. A restart before that left a disk that OpenBao does not open again. Until then the answer is `waiting`.
- Managed Vault: `vault/continue` refuses an onboarding whose keys an earlier build made without the recovery login. It says why and creates nothing.
