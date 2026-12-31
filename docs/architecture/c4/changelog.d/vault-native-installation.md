## 2026-12-31: Guarded native Vault edge installation

**What changed:** The installation can reserve a separate workload VIP and system-node memory for the native edge. The Kubernetes portal can expose its dedicated mTLS listener on a fixed private VIP. The edge uses an immutable ConfigMap named from its exact, newline-terminated content and an explicit immutable TLS Secret reference that cannot reuse a private Vault Secret name.

**Why:** The workload edge must reach only the pinned portal listener, never an OpenBao or public portal fallback. Chart updates and TLS renewal can replace those references without mutating or deleting objects still in use; publication remains gated on verified lifecycle ownership.
