## 2026-12-27: Publish the sandbox import worker

**What changed**
- `docker.yml` builds, scans and publishes `proxcloud-sandbox-import`. The platform BOM can pin it by digest.
- In project registry mode the worker accepts `/token` on that registry and copies a digest from the project's own repository. Installer policies keep their exact source lists.

**Why**
- The project registry uses a different token path. It needs a published worker that can use it without changing the installer's registry rules.

**Diagrams updated:** `c2-containers.md` (C2c).

**Files:** `.github/workflows/docker.yml`, `deploy/sandbox-import.Dockerfile`, `internal/platformlife/bom.go`, `internal/sandboximport`.
