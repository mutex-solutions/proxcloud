## 2026-12-31: replace a Vault login with an overlap and issue CLI tokens

**What changed:** A replacement is a second login row with the same name and path. The transaction that activates it shortens or blocks the old row and writes the audit record; the one-minute maintenance pass removes the old role and sessions after the deadline. `POST /token` issues an orphan token of two new namespace token roles, `pc-kv-cli-read` and `pc-kv-cli-write`, which the private edge now accepts. The request context carries the verified expiry of the sign-in, and the token never ends later. The session row and the audit record are saved before the token leaves the portal.

**Why:** A workload needs time to take over a new credential, but an old one must have an enforced end. A person at a command line needs a token that is not an application credential and that ends with the sign-in.

**Diagrams updated:** none. Updated the code view.
