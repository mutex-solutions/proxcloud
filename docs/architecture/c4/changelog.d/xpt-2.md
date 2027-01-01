## 2026-12-31: Reverse names of public addresses

**What changed:** New component "Reverse names", `internal/cloud/reversedns`: collection `dns_ptr` with one row per address, and
`dns_reverse_network` and `dns_reverse_zone`, which nothing fills yet. New maintenance job `reverseNames`. Customer routes for the public
addresses of a project and their reverse names. The teardown of a project ends its rows. API level 13.

**Why:** A mail server needs an address whose reverse name is its own. The portal keeps what the customer wants apart from what the DNS
says, so that a released address, a lost answer or a second change never leaves a name that nobody takes out.

**Diagrams updated:** c3-components.md (row "Reverse names"), c4-code.md
