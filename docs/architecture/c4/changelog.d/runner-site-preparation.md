## 2026-12-31: Separate runner site preparation from admission

**What changed**
- The admin preparation route holds the portal SDN lock and uses the Proxmox SDN lock to check pending changes and create missing objects through the guarded apply. It verifies readback and the SDN status of every listed node without granting admission or starting VMs.
- Admission fingerprints only the dedicated runner network. It still checks current visibility, deny coverage, overlaps and firewall enforcement.

**Why**
- The network must exist before packet tests can qualify it. Unrelated tenant edits should not invalidate those tests.

**Diagrams updated:** c4-code.md (C4.3).
