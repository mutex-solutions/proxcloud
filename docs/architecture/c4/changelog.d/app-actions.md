## 2026-12-31: Changes to installed apps

The project API serializes app actions with the runner and deletion using the app lock. It queues a new run in the same transaction as the requested settings, sealed secrets and bundle reference. Replacing a certificate wait records the previous request's audit event in that transaction. The old job stops on its next claim. Each event identifies the caller, job, action and changed field names, not their values.

The runner keeps the last working links until success and retires the previous DNS name after health checks. If a change fails, certificate delivery uses the last successful bundle, settings and sealed secrets. It defers delivery for any role whose certificate names have changed.
