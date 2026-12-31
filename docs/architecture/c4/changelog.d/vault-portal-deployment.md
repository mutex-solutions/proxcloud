## 2026-12-31: Vault continuity on portal deployments

**What changed:** Compose overlays attach the independent continuity disk and, separately, expose the private native mTLS listener. The portal chart mounts an existing disk on one pinned API replica and fixes the root permissions only when the marker matches. Compose checks portal database records before replacing the API with a version that may lack the Vault access gate.

**Why:** Operators can attach continuity storage without rolling it back with the portal database or bucket, expose the edge listener without public ingress, and avoid losing the access gate while Vault state is present.

**Diagrams updated:** C2 deployment notes.
