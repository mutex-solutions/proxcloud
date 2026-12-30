## 2026-12-30: Retry sign-in refusals in place

**What changed:** The customer console's `sso_unavailable` refusal retries the refused request and first sign-in user initialization without reloading the page. The OIDC discovery tests hold the shortened retry waits and reject a zero wait. A project-package guard keeps customer project answers on `answerProject`.

**Why:** Retrying a sign-in rules refusal should not reload the console, and the project answer contract had no guard against a later handler bypassing owner normalization. Refs #721.

**Diagrams updated:** None.
