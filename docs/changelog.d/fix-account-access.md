### Fixed

- When you give an operator a role, the dialog explains that a name without `@` must be the account ID, not a username.
- Starting a user deletion stops personal Vault sessions and promotion code redemption, even if removing the login takes longer.
- Deleting a user removes their local operator grant. Grants in a separate operator realm are unchanged.
- If your organization requires SSO, the sandbox API keys of the members it covers stop working after the upgrade (`403 sso_required`), as their API and registry tokens already did. Use a service account key for automation: those keep working, and so do the keys of break-glass owners. The SSO page now says so.
- Required SSO now also refuses the API and registry tokens that covered members made after it was turned on, on sites where the operator console or the Admin API has no client ID configured. Such sites let them through before.
- Opening a tab with an older sign-in token no longer undoes email confirmation. The token that was issued last decides, also if an older one arrives after it.
- Project members no longer receive another invitation just because they have not confirmed their email address. Upper and lower case in the address make no difference.
- If two operator accounts have the same e-mail address, the role given to one account ID no longer decides for the other account. An account with no role of its own is refused and appears in the list as `REVOKED`, where you can give it one. Accounts that were already using the other's role keep it.
- Operator accounts that sign in for the first time at the same moment under one address all stay tied to the role of that address.
- Accepting an invitation uses the email confirmation in the current sign-in token, also if the console has not refreshed the account yet.
- Changing or revoking an operator's role changes the row you picked, also if the person has a second one.
