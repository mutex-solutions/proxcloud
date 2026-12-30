## 2026-12-30: Managed Vault custody challenge

**What changed:** An internal helper encrypts the installation's authenticated seal and break-glass AppRole to one fingerprint-checked recipient using the existing OpenPGP dependency. The operator's answer consumes a challenge and returns only non-secret receipt fields.

**Why:** Merely delivering bytes does not prove that the named operator can decrypt them. The receipt is specific to the kit and seal generation, not permission to register a provider or admit data.

**Diagrams updated:** none; updated the lifecycle code view.
