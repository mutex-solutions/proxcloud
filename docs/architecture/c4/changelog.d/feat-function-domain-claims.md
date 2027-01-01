## 2026-12-31: Function domain claims and retirement

**What changed:** The project service stores function domain bindings in `function_domains`. PostgreSQL serializes admission per provider and project and enforces one claim per hostname across providers. Function deletion marks the binding in the same transaction. Project teardown starts retirement before deleting function namespaces and waits for retirement before removing DNS and certificate resources.

**Why:** A draft must not block another project, and a failed namespace deletion must not leave a domain in service indefinitely.

**Diagrams updated:** none.
