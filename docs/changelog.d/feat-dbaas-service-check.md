### Added

- Managed database deletion checks the Application UID and records the database's Kubernetes LoadBalancer Service check in its history. If the record cannot be saved, cleanup keeps the marker and retries.
