## 2026-12-31: Gate for the public function edge

**What changed:** A platform run can record the public edge it built in `config.sandbox.functions.publicEdge` of the sandbox provider. The provider API never accepts that key from an operator. The admin service asks the project service for recent reports of the public proxy before it takes public access, and both take one PostgreSQL lock per provider: domain admission, and a provider deletion or move. A move removes the key, since the edge stands on the old cluster.

**Why:** A deletion or move that overlaps the admission of a custom domain must not leave that domain without its edge.

**Diagrams updated:** none.
