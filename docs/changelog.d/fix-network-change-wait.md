### Fixed

- Creating, changing or deleting a network on a busy site no longer fails at once when another network change runs. The request waits for up to 20 seconds and answers `409` with `Retry-After` only when the site is still busy then.
- Project deletions finish on a busy site. A deletion waits up to 4 minutes for other network changes, and up to four projects are deleted side by side, so one slow project no longer holds up the others.
- A project deletion or a sync that has to wait for another network change logs an INFO line with the reason. It is no longer an ERROR.
