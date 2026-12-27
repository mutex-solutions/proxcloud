## 2026-12-27: activity and checked tag removal in the registry front

**What changed**
- The front keeps up to 100,000 push and pull notes in memory, including the batch awaiting acknowledgment. Only the portal can collect them with `GET /activity` or request a conditional tag delete. The current chart and portal do not use these operations.
- With `Not-Pulled: 1`, the front checks the image and its parts. It reads indexes from Zot only at delete time. It keeps the tag if the tree is incomplete, has more than 100 parts or contains an index larger than 1 MiB.
- The front reads each manifest before waiting to write it. It allows 4 MiB per body, 64 MiB across projects and a separate 16 MiB for the portal. A full buffer budget or a 15-second wait for a repository returns 503 with `Retry-After`.

**Why**
- A digest alone cannot show a second push of the same image. The front sees each manifest write and can hold the repository lock from the check through Zot's delete. A restart or a gap in the notes invalidates earlier decisions.

**Diagrams updated:** none (c3-components.md, row “Container registry, front”).
