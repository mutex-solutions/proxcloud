### Added

- When the operator has switched project metrics on, the customer console offers the level **Metrics** for new project access tokens, also for those of a service account. After creating one it shows a Prometheus job with the address of the project, without the token. A new guide, shown only then, explains the series, useful queries and how to replace a token.

### Fixed

- The customer console works with an API address that ends in a slash. Before, its requests had two slashes in the path and the API did not find them.
