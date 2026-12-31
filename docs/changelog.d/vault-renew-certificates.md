### Added

- Managed Vault: `POST …/vault/certificates/renew`, in the console **Renew the certificates**, renews the private certificates of the voters, the private edge and the portal. They last two years, and nothing renewed them: at their end Vault closed for every project. The action also works after that end. It restarts three voters one at a time; with one voter Vault does not answer for about a minute.
- The Vault status shows when the private certificates end, and the Check warns 60 days before.

### Changed

- A Vault recovery is refused before anything closes when the portal's certificate for Vault has ended. Before, it stopped in the middle.
