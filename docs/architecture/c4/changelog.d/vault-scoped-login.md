## 2026-12-30: Private Vault operation identities

**What changed:** The mTLS edge accepts root AppRole login without a bearer token and six fixed child role, policy and issuance paths. Issuance verifies the returned policy, token type and TTL; cleanup revokes each issued token even after request cancellation.

**Why:** Tenant operations must not inherit the installation provisioner's authority. A broader grant, unexpected namespace selector or failed cleanup cannot return a successful result.

**Diagrams updated:** none; private client and edge contract only.
