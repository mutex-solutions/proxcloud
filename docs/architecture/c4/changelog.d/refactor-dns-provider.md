## 2026-12-27: DNS tokens open a provider driver

**What changed**
- The provider table opens a `Driver` to list domains and write or remove one TXT value. Cloudflare also opens the
  existing record editor through `Zoner`. The HTTP client drops request URLs and provider text from errors.

**Why**
- Checking a token and proving a certificate need the same TXT operations, but neither needs a whole zone editor.
  The token store and cleanup journal stay independent of the provider's API.

**Diagrams updated:** c3-components.md (DNS tokens)
