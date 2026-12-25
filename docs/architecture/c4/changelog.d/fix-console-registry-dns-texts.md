## 2026-12-26: the public image registries are drawn as implemented

**What changed**
- Public image registries (docker.io, ghcr.io, quay.io): Planned -> Implemented in the context diagram. The table said so already.

**Why**
- The job `functionFollow` reads the digests of followed tags there. The change that brought it left the box dashed.

**Diagrams updated:** c1-context.md
