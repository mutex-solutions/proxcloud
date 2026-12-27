### Added

- **Go live for copied disks.** Operators can hand a ready copy to its project with a name, a CPU flavor and a private
  network, started once or stopped. A repaired guest keeps the address that the repair wrote into it. Billing starts
  when the server belongs to the project. The [migration job](docs/api.md#operator-disk-migrations) stops without a
  charge when the VM, its pool or its configuration is not what it recorded.
