## 2026-12-31: An invitation for another address is refused as such before the address is proven

**What changed:** `user.MayTakeInvitation` compares the account's address with the invited one also while the account's is unproven. Another address answers `403` with `errors.details.reason` `other_address` and the invited address masked, before and after the confirmation. The customer console then offers no address confirmation.

**Why:** the person confirmed an address that could never take the invitation. The comparison reads only the account's own address and the invitation, so the answer does not tell whether another account exists.

**Diagrams updated:** none.
