## 2026-12-31: Execute coding turns in disposable project sandboxes

The API's opt-in coding worker claims `coding.turn/v1` jobs with renewable leases. It records the sandbox identity before creation and records dispatch before starting the run. A later worker can replace an incomplete setup or poll an already dispatched turn without starting it again. Checked changes and redacted results are saved before normal sandbox deletion. A sweep handles turns whose jobs are no longer live.

See [durable jobs](../../../durable-jobs.md) and [managed sandboxes](../../../managed-sandbox.md).
