### Added

- The manual explains guest sign-in from other Microsoft tenants: the steps in Entra and in the console, what is checked, who cannot come in, what happens when a guest leaves or the provider is removed, and the cause of each refusal.

### Fixed

- After an organization removes its Microsoft provider, nobody who was joining as a guest at that moment stays a member, gets an account as a guest, or keeps an API token, project token, registry token or sandbox key. Removing the provider now also deletes the sandbox keys of its guests.
- An email address that only an organization's identity provider vouched for no longer counts as confirmed for somebody whom ProxCloud refused and who then signs in with a password. This holds for every provider with **Trust email from the provider** on, with and without guests. While the provider exists the person is refused (`sso_idp_mismatch`); after it is removed the account starts with an unconfirmed address.
- An organization's identity provider can no longer change the address of an account that exists. Before, a later sign-in through the provider gave the account whatever address the provider sent, and with **Trust email from the provider** on it counted as confirmed, so the account could accept invitations of other organizations to that address.
- When a save of an organization's identity provider is refused halfway, **Trust email from the provider** no longer stays on in Keycloak while ProxCloud shows it off. The API turns it off there within 5 minutes, and people whose account the provider makes after that can confirm their address by mail and use it.

### Changed

- An account gets its address and name from an organization's provider at the first sign-in only. A later change at the provider does not follow; the operator can change the address in Keycloak. Groups are still read at every sign-in.

### Upgrade notes

- The Keycloak realm job adds the user attribute `sso_origin`, which only an administrator can see and edit. If you run Keycloak without the job, apply `files/keycloak-sso.json` of the chart again. The API then marks the accounts that existing organization providers made, within 5 minutes.
- Keycloak accounts that are linked to an organization's provider and were never used in ProxCloud count as made by that provider. They may have to confirm their address again.
- The API changes the sync mode of existing organization providers in Keycloak from `FORCE` to `IMPORT` within 5 minutes. Accounts whose address a provider changed before the upgrade keep it if they have been used in ProxCloud: they cannot be told apart from others. To check, look in Keycloak for users linked to an `org-…` provider whose address is not in that organization's domains.
