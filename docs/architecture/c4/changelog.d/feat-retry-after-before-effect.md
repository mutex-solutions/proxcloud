## 2026-12-29: Retry-After on refusals made before any effect

**What changed:** `httpx.HTTPError` has a `RetryAfter` field in seconds and `httpx.WriteError` writes it as the
`Retry-After` header. Three refusals of the project API set it: a server that is still being created (10 seconds, as
before, now through the field instead of a match on the sentence), a network change that found the site's network
lock taken (5 seconds), and a security group create that found the firewall busy (5 seconds). The API level is 2.

**Why:** A client that automates changes needs to tell "nothing happened, send it again" from "something may have
happened, look first". The header now carries the first meaning on a `409`. It is set only where the code shows the
refusal comes before any write. Other firewall changes are several writes, so their busy answer carries no header.

**Diagrams updated:** none.
