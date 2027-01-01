## 2026-12-31: Function domain routes

**What changed:** The project service has routes to read, add and remove a function's custom domain. They work on the `function_domains` record only and derive the status from it, the current eligibility and the database clock. The minute maintenance job stays the only caller of DNS, the certificate authority and the cluster.

**Why:** A request must not wait for an outside service, and a domain must stay readable and removable when its location is switched off or cannot be reached.

**Diagrams updated:** none.
