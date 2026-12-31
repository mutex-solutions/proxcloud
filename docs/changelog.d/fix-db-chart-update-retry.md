### Fixed

- **Bump** of a database chart answered `409 database or backup settings changed` when ArgoCD wrote the status of that
  database at the same moment. The portal now reads the database again and repeats the update.
