## 2026-12-31: The customer console starts Keycloak's address confirmation

**What changed:** the customer console signs in with `kc_action=VERIFY_EMAIL` for a person whose address is not proven. `account.Handler` reads the customer realm's mail server through `sso.KCAdmin.HasMail` and answers `canConfirmEmail` in `GET /account/details`. The console posts `/user` again when the token of the same session starts to say that the address is proven.

**Why:** an invitation needs a proven address, and a person who registered with a password had no way to prove one. Keycloak has the action, the mail and the proof already, so the portal sends no mail and keeps no token.

**Diagrams updated:** none (component table of C3).
