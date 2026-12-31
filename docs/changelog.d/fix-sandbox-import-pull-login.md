### Fixed

- Importing a sandbox template from the registry works on a site that the installer built. Every import ended with `trusted import worker outcome could not be confirmed`, because the portal tried to read a registry login that it has no right to read. The sandbox registry now supplies the import worker's read-only login itself. Run `make upgrade` so that the registry and its admission policy move with the portal. A project's first import can wait about 30 seconds for its login.
