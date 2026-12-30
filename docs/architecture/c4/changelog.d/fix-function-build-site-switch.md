## 2026-12-30: Function build site consent

**What changed:** The executor exposes a database-only site offer check. Admission, start and rollout claims require positive consent. Observation continues during outages and after a switch-off; a confirmed switch-off supersedes the attempt.

**Why:** Capacity and temporary API failures are not a request to cancel an existing pod. An explicit switch-off must prevent handover even after a successful push.

**Diagrams updated:** none. This is a check within the function build worker.
