## 2026-12-31: one admission for changes from the console and the OpenBao clients

**What changed:** The workload edge and the portal's native listener accept five more typed requests: KV write, delete and undelete of a version, Transit encrypt and decrypt. The portal turns each into the console's own operation, with the project lock, rate, inventory and audit action of the console and the original token of the person at Vault.

**Why:** A second write path beside the console would race it for the same version and the last free place, and could go past the limits of the project.

**Diagrams updated:** none. Updated the code view.
