## 2026-12-25: Release images get their tag last, once, and are attested

**What changed**
- `docker.yml` on a `v*` tag pushes each image under a tag of the run, signs all digests in the job `attest`, and sets
  the release's tag in the job `tag-images` (`.github/scripts/release_images.py`), only on an attested image and never over
  another one.
- `helm.yml` attests the app chart. Every chart job checks the tagged commit, one pinned Helm release and, for the app
  chart, the sha256 of the bundled charts before the registry login.
- `sandbox-templates.yml` publishes from `main` or a release branch only, and its job `pin` holds the right to write to
  the repository apart from the build.
- The Proxmox token of the two template workflows is in the two steps that use it, and both run on `main` only.

**Why**
- A moved or replaced release image left no trace, and running the job of an old tag again replaced the images of that
  release. A release that stopped half way must stay repairable by running its failed jobs again.

**Diagrams updated:** `c2-containers.md` (C2c, the edges of `docker.yml`, `sandbox-templates.yml` and `helm.yml` to the
registry).

**Files:** `.github/workflows/{docker,helm,charts-mirror,capmox,sandbox-templates,vm-templates,k8s-node-templates}.yml`,
`.github/scripts/{release_images.py,release_policy.py,install_helm.sh,publish_chart.sh}`,
`deploy/charts/proxcloud/charts.sha256`.
