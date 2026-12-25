### Fixed

- **After managed services with object storage were removed, the store's settings can be changed before the next install**
  (`internal/platformlife/objectstore_preserve.go`). The save answered `409` for good, "existing stores must be preserved",
  because of the provider that a removal keeps for the next install, although the stores and their data had been deleted
  with the operator's approval.
