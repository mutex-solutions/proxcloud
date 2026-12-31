## 2026-12-31: Deleting a user ends the credentials that act as them

**What changed:** The user delete of the console and the Admin API removes `client_api_keys`, `access_tokens`, `sandbox_api_keys` and `registry_tokens` rows that act as the person, in the transaction that removes the memberships and the row. The row is marked `deletingAt` before the identity provider is asked. A new table `deletedUsers` keeps the deleted `sub`. At start the API deletes credentials whose person is gone.

**Why:** These credentials are the portal's own; the identity provider cannot end them. A session token stays valid for some minutes after its login is gone, and every API replica has to refuse it.

**Diagrams updated:** none.
