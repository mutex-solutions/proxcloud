## 2026-12-31: Operator programs in the API image

**What changed:** `deploy/Dockerfile` also builds `cmd/s3-meter` and `cmd/vault-continuity` into the `proxcloud-api` image. The entrypoint is still the API; nothing starts the two programs by itself.

**Why:** Both write records that the API reads, so they have to be of its version. An operator with published images had neither.

**Diagrams updated:** None. No new container, listener or dependency.
