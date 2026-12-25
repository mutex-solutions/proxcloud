### Security

- **The images of a release are tagged once and signed.** A release now pushes its five images under a tag of the
  build, signs a build attestation that names each digest, and sets `vX.Y.Z` last, on attested images only. A tag that
  exists is kept when this release attested its image, and anything else stops the release, so running a job again never
  replaces an image. The app chart is attested too. The release text lists the digests and the commands that check them
  ([docs/ci-release.md](docs/ci-release.md#the-images-of-a-release)), and the
  [steps for a release run that stopped half way](docs/ci-release.md#a-release-run-that-stopped-half-way) are written
  down. An existing site has nothing to do: it takes the same image names and tags. Compose, the installer and the chart
  do not check the attestation yet, and releases before `v0.18.0` have none.
- **What goes into a chart is checked before it is published** (`.github/workflows/helm.yml`): the tagged commit is on
  `main` or on a release branch, Helm is one release checked by its sha256, and the four charts inside the app chart are
  the archives listed in `deploy/charts/proxcloud/charts.sha256`.
- **The rights of the image builds are smaller.** The Proxmox token reaches the two steps of a template build that use
  it and no action beside them, and template builds run on `main` only, for a target from a list. The sandbox images are
  published from `main` or a release branch only, by a job that cannot write to the repository. A manual image build
  refuses a tag that reads like a commit, which would have replaced the image of that commit.
