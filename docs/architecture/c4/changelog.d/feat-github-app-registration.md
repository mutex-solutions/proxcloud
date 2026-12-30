## 2026-12-30: GitHub App registration

**What changed**
- The admin integrations API recognizes `GitHubApp`, verifies its key with `GET /app` and stores the two secrets encrypted. The integration key identifies the purpose and each replacement changes the generation.

**Why**
- A read-only builds App must not share a registration with a coding App that can write. Concurrent registration requests must not create duplicates or overwrite a newer key.

**Diagrams updated:** none (c3-components.md, GitHub App registration row).
