## 2026-12-29: Retry-After on refusals made before any effect

**What changed:** `httpx.HTTPError` has a `RetryAfter` field in seconds and `httpx.WriteError` writes it as the
`Retry-After` header. These refusals of the project API set it: a server that is still being created (10 seconds, as
before, now through the field instead of a match on the sentence), a network change that found the site's network
lock taken (5 seconds), and a security group change that found the firewall busy before its first write (5 seconds).
That is a group create, a rule delete, and a rule add or edit whose remote is not a group. A rule add, edit or delete
and a group delete that could not take the provider's firewall lock set it as well: that refusal now has its own
error, `pve.ErrFirewallLockBusy`, and these four take the lock before they write anything. The API level is 2.

**Why:** A client that automates changes needs to tell "nothing happened, send it again" from "something may have
happened, look first". The header now carries the first meaning on a `409`. It is set only where the code shows the
refusal comes before any write. A group delete and a rule that names a group are several writes, so their busy answer
carries no header.

**Diagrams updated:** none.
