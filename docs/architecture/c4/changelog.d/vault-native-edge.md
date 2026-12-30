## 2026-12-30: Separate native Vault ingress

**What changed:** A dedicated single-voter edge workload and address terminate public TLS. The edge's only egress is the portal's native mTLS port. The portal's isolated router derives the installation from the verified client certificate and its pinned fingerprint, accepts one namespace header, and delegates two typed operations.

**Why:** Project access and credential revocation must apply to native clients too. A namespace or Host header is not proof of the caller's installation; an unknown route must never reach OpenBao or another API handler.

**Diagrams updated:** none; the private platform edge is unchanged.
