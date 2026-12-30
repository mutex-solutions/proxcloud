### Added

- Authenticated clients can use API level 7 to identify support for project create-key lookup. Wait for every
  API replica and job worker to upgrade. An unconfirmed create is not safe to repeat, even with a row ID.
