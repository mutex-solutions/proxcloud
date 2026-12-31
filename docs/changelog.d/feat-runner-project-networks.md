### Added

- A GitHub runner pool can run on a network of its project (`networkId`), so that its jobs reach the project's
  servers. The isolated runner network stays the default. VMs on a network without DHCP get their address from the
  same table as servers, and a network or subnet cannot be deleted while a pool names it. The operator offers networks
  with DHCP and networks with fixed addresses separately, each after its own S4 test (`NetworkGates` in the site record,
  `docs/github-runners.md`). No action is needed for existing pools and site records.
