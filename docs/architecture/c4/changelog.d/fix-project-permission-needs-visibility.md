## 2026-12-31: A project permission counts only in a project its holder can see

**What changed:** `rbac.Decide` allows nothing in a project that the person cannot see. `project.Policy` answers such a person the `404` of a project that does not exist, where it answered `403` or, with a custom role of the organization, yes. `project.Policy.StillManages` is gone: `HasProjectPermission` now gives the same answer.

**Why:** Every caller had to ask for both answers, and the project invitations asked for one. The rule now holds where all of them ask.

**Diagrams updated:** none.
