## 2026-12-31: Entra guest sessions and provider removal

The SSO guard checks guest bindings before its empty-provider shortcut, including when the last Entra provider has been retired but not yet removed. Removing a provider revokes its guests' credentials and memberships and clears their Keycloak email verification before releasing their account bindings. Guest sign-in discovery uses an organization invitation or provider alias without revealing the invited address.
