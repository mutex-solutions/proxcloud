### Added

- [Project service accounts](docs/api.md#project-service-accounts) can own registry tokens and sandbox API keys. These logins keep working when the member who issued them leaves, and stop when the account is disabled or deleted or its project is moved or deleted. Use `tokenMadeBy` to find accounts whose credentials may need to be replaced when a member leaves.
