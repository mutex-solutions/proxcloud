### Fixed

- **Removing an organization's sign-in provider no longer leaves refused accounts behind.** Somebody whose first sign-in
  was refused has an empty Keycloak account for a while. When the provider was removed in that time, the account stayed
  and kept its address from signing in another way. Now the removal turns the provider off, removes the accounts it made for
  addresses outside the organization's verified domains that hold nothing (no ProxCloud user, no credential, no second
  link), and then deletes it. If Keycloak cannot turn the provider off or answer for one of them, or a user is deleted
  while the accounts are read, the removal fails and can be retried. Once it is off, the provider stays off.
  Accounts left by an earlier removal stay: delete such a user in Keycloak when its address is reported as already in use.
- **A revoked project invitation admits nobody.** A person who accepted a project invitation at the moment it was revoked
  could still join. Now either the revoke or the accept counts: an accept after the revoke answers `404`, and a revoke after
  the accept answers `404` instead of success. A join that fails leaves the invitation pending. Declining an invitation
  that was revoked and sent again meanwhile no longer removes the new one.
