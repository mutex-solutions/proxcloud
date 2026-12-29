### Added

- **Update system image** can now rebuild ordinary PostgreSQL indexes with your approval. It lists them separately from
  blockers such as unique indexes and constraints, and first tries each one on some rows, so that it drops none it could not
  create again. An index counts as rebuilt only when ProxCloud built it on the image that runs. Searches can be slower while an
  index is missing. If a build fails, the database page shows why, and lets you copy the definition, try again or leave the
  index out. A missing index does not hold a restore or an upgrade.
