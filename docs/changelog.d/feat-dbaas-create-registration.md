### Added

- Operators can opt a managed database provider into create-only registration. A lost or inconsistent create response leaves a `CREATE_UNCONFIRMED` row for review, instead of letting a later refresh adopt a database by name.
