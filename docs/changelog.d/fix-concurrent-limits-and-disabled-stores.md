### Fixed

- Concurrent file share creates and resizes now count each other's allocations against the project quota. Shares created for Kubernetes clusters count too.
- Organization role changes now use the caller's permissions at the time of the write, even if a demotion or another role edit was in progress.
- Disabled object stores refuse new S3 keys and increases to bucket limits, including removing a limit. Customers can still list, rotate and delete existing keys and lower limits.
