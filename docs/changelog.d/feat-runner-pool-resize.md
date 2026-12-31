### Added

- A paused GitHub runner pool can be resized after it has run, in the console and with `PUT`. It keeps its GitHub scale set, and the project quota changes by the difference.

### Changed

- The longest job of a new or resized runner pool is at most 24 hours. The form explains the 30 extra minutes and the cutoff before you submit.

### Fixed

- Connecting the same GitHub App installation again, for example after a key rotation, keeps the project's runner pools working. Before, they could not resume, drain or be deleted.
- A runner pool can be drained and deleted after its GitHub App was uninstalled, once GitHub confirms that and no VM slot is left. The operator's audit log keeps the ID of the scale set that stays at GitHub.
