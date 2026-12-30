### Added

- Registered database deletions keep their row at `DELETING`. The portal recovers the original acceptance time after a lost response and uses it to end database charges independently of cleanup.
