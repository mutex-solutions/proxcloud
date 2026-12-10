## 2026-12-10: sandbox chart 0.2.4 pins a newer sandbox runtime (no new relation)

**What changed**
- Helm chart `proxcloud-sandbox` 0.2.4: `images.runtime` is the build of `main` `e039f984`, whose `sandbox-init` kills
  a command at its exec timeout (#674). It carries 0.2.3's Role for the prepull pods in mode shared. No container or
  relation is added or removed; published from `main` on 2026-12-10 and pinned by the platform BOM (chore-platform-bom-sandbox-024).

**Why**
- Chart-managed sandbox nodes got the runtime of `d26edd2e` from every chart up to 0.2.3, so a timed-out command went
  on running there (#665).

**Diagrams updated:** c2-containers.md (the row "Helm chart `proxcloud-sandbox`").
