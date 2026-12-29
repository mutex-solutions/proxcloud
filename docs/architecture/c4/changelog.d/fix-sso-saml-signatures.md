## 2026-12-29: every organization SAML provider checks signatures

**What changed**
- `representation` sets `validateSignature` for SAML as it does for OIDC, and `metadata` refuses SAML metadata that names no signing certificate. `Test` says the same before a save.
- The reconcile loop (`syncInstance`) turns the check on for a SAML instance that has it off. An instance without a certificate then refuses every sign-in; the loop logs an error for it until it is saved with one.

**Why**
- Keycloak's metadata import turns the check on only when the metadata names a certificate or asks for signed requests. A provider without a certificate has nothing to check with, so refusing its sign-ins is the only safe state.

**Diagrams updated:** none. The connections stay the same. Updated the component description in `c3-components.md`.
