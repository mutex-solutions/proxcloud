### Added

- Clients can look up a cloud create by its `Idempotency-Key` after a lost response. An uncertain result retains the key instead of allowing a duplicate create. Upgrade all API replicas and job workers before relying on this behavior.
- A create refused during validation remains retryable. A `Retry-After` header alone cannot release a key after dispatch.
