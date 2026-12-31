## 2026-12-31: Vault bootstrap material and first-start policies

**What changed:** The platform store can make and seal the private authorities, certificates, AppRoles and backup keys of one onboarding operation, and render the OpenBao self-init file with four fixed root policies. Project operation tokens are orphans. The private edge also admits two exact Raft membership reads, and the chart can place the Raft claim in another data slot.

**Why:** Nothing created the identities that the client, the edge and the evidence checks expect. A retry must install the same ones. OpenBao denies a token in a project namespace that carries the root namespace identity of its parent. A restore needs a disk of its own.

**Diagrams updated:** none; updated the code view.
