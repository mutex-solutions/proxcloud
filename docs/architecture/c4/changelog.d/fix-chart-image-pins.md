## 2026-12-31: Maintained images for Vault, Ironic and new PostgreSQL databases

**What changed:** `proxcloud-vault` runs `openbao-distroless` 2.7.4. `proxcloud-ironic` and its Compose file run Metal3 `release-40.0`. `Config.NewSystemImageRefusal` in `internal/cloud/dbaas` refuses a new PostgreSQL database where the provider's chart is older than 0.6.0. Stage 60 of the installer moves the provider that it registered to the chart of the checkout, once the site's chart registry has it.

**Why:** The images before had findings of high or critical severity with a fix, and no newer build on their line. A chart before 0.6.0 has only PostgreSQL images on Debian 11, which is out of support.

**Diagrams updated:** none.
