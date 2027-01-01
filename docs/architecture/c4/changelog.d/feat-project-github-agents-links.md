## 2026-12-31: Project GitHub links for coding tasks

**What changed:** The project GitHub endpoints route coding task links to the agents App registration, with separate sealed flows and grants. Workers read the current grant under project and registration locks; branch requests use a read-only token restricted to one repository. Project teardown removes these rows before sandbox cleanup, even if coding tasks are disabled.

**Why:** A grant for builds or managed runners must not authorize coding tasks. Repository access ends when the registration changes or the person who linked it loses their project management permission.

**Diagrams updated:** None.
