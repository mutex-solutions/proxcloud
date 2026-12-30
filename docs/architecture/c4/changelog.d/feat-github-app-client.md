## 2026-12-30: GitHub App client and function build transitions

**What changed**
- The GitHub.com adapter checks App identity and permissions, enumerates the user's installations and issues repository-scoped read requests. Function build transitions model supersession and handover without starting a job.

**Why**
- A build reads a single repository under a dedicated App. The portal must not use the template registry token or follow a redirect with an installation token.

**Diagrams updated:** none (c4-code.md, GitHub App and build state).
