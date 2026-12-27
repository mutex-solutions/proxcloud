## 2026-12-27: the gateway and registry can use an existing cert-manager issuer

**What changed**
- The platform settings can name an Issuer or ClusterIssuer. In this mode the charts render the serving Certificate
  without an Issuer. A run waits for an issued revision and the current generation to be Ready before removing
  the old solver token. On a switch from upload it requests issuance even when the upload matches the hostname.

**Why**
- Operators can use their DNS solver without giving the portal its credentials. A change of issuer keeps the same
  Certificate and serving Secret.

**Diagrams updated:** c2-containers.md (C2d and C2e), c3-components.md (registry component table).
