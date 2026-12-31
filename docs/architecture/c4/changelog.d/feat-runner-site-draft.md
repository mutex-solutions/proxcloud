## 2026-12-31: Write the runner site record from the installation

**What changed**
- An admin route drafts the private site record. It fills the provider revision, cluster, Proxmox version, template, receipts and network fingerprint through the readers that admission uses, then passes the draft through the loader and the provider and node checks of admission.
- The answer is the record with its commitment, or a list of failed checks. The approvals file stays the only thing that admits a site.

**Why**
- The record binds hashes over sealed and live data that an operator cannot compute, so no site could be admitted outside a test.
