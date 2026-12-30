## 2026-12-30: project Managed Vault console

**What changed:** The authenticated customer SPA discovers paired project service IDs and asks the project API for a matching ready overview before mounting the KV or Transit panel. The SPA never connects to OpenBao. The project API remains responsible for checking the current attachment, readiness, permission and audit requirements on every call.

**Why:** The ordinary API helper can replay a request after a 401 and expose upstream error text. Vault instead uses single-attempt, abortable, no-store fetches, with no query or mutation cache. Paths and key names are metadata, not secret labels. Only explicit actions send or receive fields, plaintext or ciphertext. Results expire after 30 seconds; leaving the view, switching scope or hiding the tab discards drafts and results. Closing cannot reverse a request already accepted by the server.

**Diagrams updated:** none. No operator actions, workload credentials, external UI, live binding or production-readiness claim.
