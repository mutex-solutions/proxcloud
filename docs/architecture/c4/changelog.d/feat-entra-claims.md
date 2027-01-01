## 2026-12-31: Entra claims from an organization's provider to the request

**What changed:** For an organization's OIDC provider with guest access whose issuer is one Microsoft Entra tenant, the API adds five mappers to the Keycloak instance. They copy `tid`, `oid`, `idp`, `email` and `xms_edov` to user attributes for administrators only. The scope `proxcloud-sso` puts them in the access token, and the API reads them into the request context.

**Why:** The API needs to know which tenant, object and home tenant Microsoft named before it can accept a guest. The claims travel the way `idp_groups` does, so there is no call to Microsoft and no stored provider token. Nothing decides with them yet.

**Diagrams updated:** the sign-in sequence in `c4-code.md` names the claims.
