### Added

- Projects can configure pull-through registry mirrors when an operator enables them. Pull a tag under `<project>/mirror/<upstream>/...` to cache the linux/amd64 image in the project's own quota. Cached images remain readable when the upstream refuses the login or limits requests. Docker Hub and anonymous access each require an explicit opt-in.
