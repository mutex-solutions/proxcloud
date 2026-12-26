## 2026-12-26: new orders on a provider

**What changed**
- The admin API changes one entry of `config.notOffered` under a row lock and records the change. Project handlers check it for new resources, including functions and both native and E2B sandboxes. Database restores and cluster gateways do not depend on the switch.
- Projects with registry images or current or revoked customer tokens can still get tokens. The check runs on request, not at startup.

**Why**
- `config.services` controls sync and metering. Using it to stop new orders could leave running servers unbilled.
