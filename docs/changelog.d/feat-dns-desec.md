### Added

- Projects can use a deSEC API token to issue and renew certificates. The portal prefers tokens checked for the exact TXT challenge name and requires the same check on a replacement deSEC token before deleting the one a certificate uses. The [DNS provider guide](docs/dns-providers.md#desec) shows how to limit writes to those names. Tested against a fake API only.
