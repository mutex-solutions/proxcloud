## 2026-12-31: Synchronize access groups from organization SSO

The SSO provisioner synchronizes groups for members signing in through the organization's own provider. The token's group source must match its session provider, and Keycloak's protected, provider-specific groups attribute must confirm the values. Under the organization lock the provisioner rechecks the provider, its retirement and the membership, then records the token issue time and last authentication in `access_signins`. Membership and its audit event commit together; reads stop counting a provider member after seven days.

Mapping a group, changing the provider's groups claim, enabling it, or verifying a new domain checks the actor's right to give the affected grants. Provider deletion retires the alias first and uses the organization lock to remove the provider, mappings, group memberships and sign-in rows.
