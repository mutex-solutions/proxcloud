## 2026-12-31: Publish a reviewed coding task from the portal

**What changed:** The project API verifies the sealed patch and its digest for both review and publication. Under a PostgreSQL advisory lock per task, it stores the digest, title and commit time before calling `githubapp.Client.OpenDraft`. The resulting pull and `CODING_DRAFT_CREATE` audit event commit in one transaction.

**Why:** A follow-up cannot replace a change during publication. After a lost reply, another API replica can repeat the same GitHub operation without creating a second branch, pull request or audit entry.

**Diagrams updated:** None.
