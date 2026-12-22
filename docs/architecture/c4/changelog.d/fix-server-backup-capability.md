## 2026-12-22: PR #1123 Project API exposes server backup create eligibility

**What changed**
- The project API and Setup status apply the backup create path's shared-store rule to the last storage detection.
  The customer console uses a separate create capability and keeps existing archive actions available.
- Files: `internal/cloud/pve/{backup,capability}.go`, `internal/platform/project/clientcloud.go`,
  `internal/platform/admin/setupstatus.go`, `web/client/src/pages/servers/ServerDetailPage.tsx`.

**Why**
- A configured store can hold old archives even when the API refuses to create new ones there.

**Diagrams updated:** `c3-components.md` (Server backups row).
