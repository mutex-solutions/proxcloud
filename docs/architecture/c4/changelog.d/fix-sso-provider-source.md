## 2026-12-29: the server behind an organization's identity provider is fixed

**What changed**
- `sso.Service.Put` refuses another protocol, metadata URL or client ID for a configured provider, and `push` refuses metadata that names another issuer. The issuer (SAML: entity ID) is stored in the provider's document (`Issuer`); the reconcile loop takes it from the Keycloak instance for providers saved before. A lost instance is made again only with that issuer.
- `Repo.exclusive` runs the changes of one provider in Keycloak and the database one after the other on all replicas (advisory lock `sso-provider:<alias>`). The metadata is fetched before the lock. A save that finds the provider changed since it read it answers 409. An instance left under a draft's alias is deleted before the first save makes a new one.

**Why**
- Keycloak links accounts to the alias of a provider. The alias may only ever stand for the server the accounts were linked to.

**Diagrams updated:** none. The connections stay the same. Updated the component description in `c3-components.md`.
