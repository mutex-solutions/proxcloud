### Added

- Operators can [correct the record of a physical server](../metal-delivery.md#a-machine-that-was-repaired-or-cannot-be-repaired) after a disk, network card or mainboard was replaced or a value was mistyped, and write off a server that cannot be repaired. Before, such a server stayed quarantined for ever, and so did the return of its rental, its address and the deletion of its project. Both are on the page **Physical servers** and in the Admin API.

### Fixed

- A project with a rented physical server can no longer be moved to a billing profile that is not active, or to an organization without one. The server would have gone on running without a charge.
