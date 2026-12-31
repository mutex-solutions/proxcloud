## 2026-12-31: serve the requests of the OpenBao clients at the workload edge

**What changed:** The workload edge and the portal's native listener accept eight typed requests instead of two: AppRole login, KV read, version metadata, directory list, mount lookup, token lookup, capabilities and self-revocation. Reads of values and versions use the caller's own token. The portal answers the other lookups from its session record and inventory, because the generated policies give a token no access to them. Metadata and lists need the session of a person.

**Why:** The Agent and the command line look up the mount and the token around each read. Without these answers, neither works against the endpoint. A general proxy would expose routes that the portal cannot check.

**Diagrams updated:** none. Updated the code view.
