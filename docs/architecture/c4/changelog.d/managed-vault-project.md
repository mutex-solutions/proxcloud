## 2026-12-30: gate the Managed Vault project API

**What changed:** Fixed project routes check session origin, membership, location, binding and quota. The typed client reads version metadata and changes version visibility. Project operations use synchronous intent and outcome events. Generic teardown refuses Vault ownership.

**Why:** A missing or disabled provider, stale policy or failed audit must not expose values. Uncertain creates must not free a quota slot.

**Diagrams updated:** none. Updated the code view; no active binding source, public listener or deployment change.
