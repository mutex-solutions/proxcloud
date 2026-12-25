## 2026-12-25: CI compares what the platform installs with upstream

**What changed**
- A new workflow, `bom-upstream.yml`, runs `.github/scripts/bom_upstream.py` every day on `main` and on the newest
  release branch: the newest version of every third-party component of the platform BOM, the installer, our charts and
  the Compose file, and a scan of their images. One job may write, and only one issue.
- A release pull request runs the same steps in `test.yml` (job `bom-upstream`, in `test-gate`). A `v*` tag is refused
  without a green run at its commit of the last 48 hours (`release_policy.py upstream`, in `docker.yml` and `helm.yml`).
- `deploy/platform/upstream-holds.json` holds the dated reasons for what stays behind. It is not in any image.
- CI now also reads GitHub's release lists and the upstream registries' tag lists, without a login. No container,
  external system or trust boundary of an installed site changes.

**Why**
- `bom-verify.yml` proves that a pin is still served, not that it is current, and Dependabot does not read the BOM: a
  fix that upstream had published could stay unseen through a release.

**Diagrams updated:** c2-containers.md (CI row).
