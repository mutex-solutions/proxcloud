### Added

- Organizations using Microsoft Entra single sign-on can admit B2B guests from other tenants. Guest access is off by default. Choose only people with a pending organization invitation, or all B2B guests of your tenant. Add `email` and `xms_edov` to the app registration's ID token so ProxCloud can check the guest's address at first sign-in.

### Upgrade notes

- Wait for all API replicas to reach API level 13 before enabling guest access. No data migration is needed.
- **Before going back to an older version, remove guests from the organization or remove the provider while this version still runs.** Older versions refuse guest sign-ins through the provider but allow their API tokens and password sessions regardless of the guest setting. Saving the provider on an older version drops `guestAccess`. Removing it there leaves guest accounts without a provider binding. After upgrading again, those accounts are refused until an operator deletes them.
