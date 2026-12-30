## 2026-12-31: Distinguish a failed management read from an empty cluster inventory

**What changed:** Added a route fixture for failed Kubernetes inventory reads, followed by a successful read of the same missing cluster. Covered the all-or-nothing image pin checks used by pruning and clarified the operator guide. Refs #721.

**Why:** A failed refresh must not remove a cached cluster, and a partially parsed image list is not a safe basis for removing workers.

**Diagrams updated:** none. No runtime or permission change.
