### Added

- The GitHub runner image is built weekly and exported like the other VM images, to the public package `proxcloud-vm-ubuntu-2404-runner` ([how](docs/runner-image.md)). The first image is not published yet. The VM catalog does not list it, so customers never see it as an OS.

### Fixed

- **System > Template updates** offers the runner image that the operator approved, also when the public VM catalog is in use and without a GitHub token. It offers exactly the approved digest, never a newer one, and no longer once the publisher has withdrawn it. Before, the page never showed it.
