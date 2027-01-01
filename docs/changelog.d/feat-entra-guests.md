### Added

- An organization that signs in through its own Microsoft Entra tenant can let in B2B guests from other tenants. It is
  off by default. Under **Single sign-on** choose only people with a pending organization invitation, or every guest of
  the tenant, and add the optional claims `email` and `xms_edov` to the ID token of the app registration in Entra.
  A guest signs in from the organization invitation the first time and with a sign-in address of their own later. The
  account belongs to that organization, tenant and person: a password or another provider does not open it, and the
  guest can take invitations of that organization and its projects only. The Members page marks guests, and the operator
  console shows the setting of each provider.
- Removing single sign-on takes its guests out of the organization and its projects and deletes their API tokens,
  project tokens, registry tokens and sandbox keys, also for somebody who is joining at that moment. The console asks
  first. The manual has the steps in Entra and in the console, what is checked, who cannot come in, and the cause of
  each refusal ([Single Sign-On](../../web/client/src/docs/content/self-hosting/sso.md)).

### Changed

- An account gets its address and name from an organization's provider at the first sign-in only. A later change at the
  provider does not follow; the operator can change the address in Keycloak. Groups are still read at every sign-in.

### Fixed

- An email address that only an organization's identity provider vouched for no longer counts as confirmed for somebody
  whom ProxCloud refused and who then signs in with a password. This holds for every provider with **Trust email from
  the provider** on, with and without guests. While the provider exists the person is refused (`sso_idp_mismatch`);
  after it is removed the account starts with an unconfirmed address.
- An organization's identity provider can no longer change the address of an account that exists. Before, a later
  sign-in through the provider gave the account whatever address the provider sent, and with **Trust email from the
  provider** on it counted as confirmed, so the account could accept invitations of other organizations to that address.
- When a save of an organization's identity provider is refused halfway, **Trust email from the provider** no longer
  stays on in Keycloak while ProxCloud shows it off. The API turns it off there within 5 minutes, and people whose
  account the provider makes after that can confirm their address by mail and use it.
- With several API replicas, the first people who sign in through the site's first organization provider are checked on
  every replica right away. Before, a replica could let them in for up to a minute without looking at the verified
  domains.
- When the first save of an organization's identity provider breaks off, nobody can sign in through what it left in
  Keycloak. Before, a site without another organization provider let these people in unchecked.
- Saving an organization's identity provider fails when Keycloak answers that the provider or one of its claim mappers
  does not exist. Before, the save counted as done, also without the mapper that reads the groups.

### Upgrade notes

- Wait for all API replicas to reach API level 13 before you let guests in. No data migration is needed.
- The Keycloak realm job adds the user attributes `entra_tid`, `entra_oid`, `entra_idp`, `entra_email`, `entra_edov` and
  `sso_origin`, which only an administrator can see and edit, and a mapper for each of the five `entra_` attributes to
  the client scope `proxcloud-sso`. If you run Keycloak without the job, apply `files/keycloak-sso.json` of the chart
  again. The API then marks the accounts that existing organization providers made, within 5 minutes.
- Keycloak accounts that are linked to an organization's provider and were never used in ProxCloud count as made by that
  provider. They may have to confirm their address again.
- The API changes the sync mode of existing organization providers in Keycloak from `FORCE` to `IMPORT` within 5
  minutes. Accounts whose address a provider changed before the upgrade keep it if they have been used in ProxCloud:
  they cannot be told apart from others. To check, look in Keycloak for users linked to an `org-…` provider whose
  address is not in that organization's domains.
- **Before going back to an older version, remove the guests from the organization or remove the provider while this
  version still runs.** Older versions refuse guest sign-ins through the provider but allow their API tokens and
  password sessions whatever the guest setting says. Saving the provider there drops the setting. Removing it there
  leaves guest accounts without a provider: after the next upgrade they are refused until an operator deletes them.
