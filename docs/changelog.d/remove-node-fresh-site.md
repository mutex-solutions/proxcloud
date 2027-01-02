### Fixed

- `make remove-node` no longer stops with a lock file error on a site directory that has no `generated/` folder, such as
  a site restored to a new installer host. The command now creates the folder first.
