## 2026-12-31: Vault sign-in through the native edge

**What changed:** The public Vault edge and the portal's native listener accept two more requests: the start of an OIDC sign-in and the exchange of its code. The portal passes them to the namespace of the request over the private edge, checks the claims of the answer against the strict SSO rules and the current rights, and saves a human session with its audit record before it gives out the token.

**Why:** OpenBao alone cannot see a removed member, a disabled provider or a suspended project. Its own state is single-use and belongs to the mount of one namespace, so the portal keeps no second copy of it.
