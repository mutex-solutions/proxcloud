### Added

- Physical server rentals can be [installed and delivered](../metal-delivery.md#installation-and-delivery-of-a-rental) by the portal through the install engine. The image is written with a config drive while the server is on the service network only. The server is then switched off, by an answer of its BMC, until its port to the project's network is open, and started once. It counts as delivered when it uses its address and its gateway answers. A failed installation is powered off first, isolated, quarantined and not charged.
- Operators can [return a rental](../metal-delivery.md#return-of-a-rental) or cancel its installation with one call. The charge ends at that moment. The server is isolated, every disk is erased and found again, its boot mode, secure boot state and firmware versions are compared with those from before, and then it is back in stock with its address free.
- When the install engine or the portal lost its database, new work of the site waits, `GET /metal/stock` lists the differences, and a running rental gets its record back with [`adopt`](../metal-delivery.md#when-the-engine-or-the-portal-lost-its-database), without a power request.

### Fixed

- The authorized return of a physical server is recorded, with its time, also while a planned Kubernetes worker on it still has to be detached. Before, the return was refused. Isolation and release still wait for the worker.
- The machine job no longer trusts the engine's power state while the engine works on that server.
