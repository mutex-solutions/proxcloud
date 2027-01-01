## 2026-12-31: Store coding tasks, their texts and model keys

**What changed:** `internal/coding.Store` keeps tasks, texts and model keys in three new tables (`coding_tasks`, `coding_texts`, `coding_keys`), and the project handler serves them under `/project/{id}/coding`. A start or a message writes the task, the sealed text and the durable job `coding.turn/v1` in one transaction that holds the project's row. Project teardown removes the rows, also where coding tasks are switched off again.

**Why:** The lock on the project's row makes its limits hold over several replicas and lets no task appear behind a teardown. Texts and key values are encrypted and bound to their row; the job carries ids alone.

**Diagrams updated:** None.
