## 2026-12-29: migration repair CD delivery

**What changed:** The Compose installer can persist a read-only mount of the repair CD directory into the API container. The worker's verification flow is unchanged. The CD's published OCI reference and ISO checksum are pinned together.

**Why:** Proxmox ISO listings may not include a digest. Every API worker needs the same ISO locally to verify it before use.

**Diagrams updated:** none; the [disk migration code view](c4-code.md) documents the mount.
