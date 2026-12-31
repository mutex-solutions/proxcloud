### Fixed

- The portal chart rejects a required local standby count that cannot be met. A site override of `cnpg.instances: 1` could otherwise leave the three-host preview waiting for a standby that does not exist.
