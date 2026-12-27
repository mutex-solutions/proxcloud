### Added

- [Project service accounts](docs/api.md#project-service-accounts) let jobs use expiring tokens that keep working when the person who created them leaves. Disabling an account revokes its tokens. Moving a project disables all its accounts. The audit log records credential changes on moves and deletions.

### Fixed

- The API access log hides project tokens pasted into request paths. Revoke tokens by ID, not by secret.
- A project move now fails if the source organization has changed. A failed move no longer leaves the project on billing hold.
