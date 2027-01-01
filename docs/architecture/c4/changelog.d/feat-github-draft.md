## 2026-12-31: Separate GitHub read and draft publication permissions

**What changed**
- `internal/githubapp` lends the sandbox a single-repository read token for a fetch. `OpenDraft` checks the linker's current push access and the changed paths, modes and blob IDs against the original commit before requesting a separate write token. Only the portal uses that token.

**Why**
- A fixed parent, contents and commit date let a retry recover the same branch and draft after a lost reply without updating an existing ref. A repository without drafts gets a compare link instead of a regular pull request.

**Diagrams updated:** none (GitHub App client).
