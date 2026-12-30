## 2026-12-30: registered database Kubernetes release receipt

**What changed:** Row-driven maintenance and teardown verify engine, Service, pod and volume inventories and commit release evidence before marker deletion. Only a fresh absence check permits transactional archive.

**Why:** A lost response, delayed finalizer or stale inventory must not turn an outstanding registered delete into a completed one.

**C4 updated:** `c4-code.md`. Opt-in requires PVC and PV inventory read access; default permissions are unchanged.
