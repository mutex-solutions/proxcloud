# Private runner image release review

**There is no released image.** `inputs-v1.json` pins what an image is built from; `builder-v1.json` and `published-v1.json` in `images/runner-release/` still have `reviewed: null`. An operator who built or obtained an image approves its full OCI digest for the own installation in [`PROXCLOUD_GITHUB_RUNNER_APPROVALS_FILE`](github-runners.md#approve-the-image-and-the-site); no tag or request can. The steps below are for an image that a release approves for everybody. The package must not enter the tenant catalog. The public `private-runner-release.yml` checks source contracts against inert fixtures only; it has `contents: read`, no registry access, no artifact upload, no OIDC token and no attestation permission. It neither builds nor blesses an existing disk.

### 1. Review the inputs and enroll an independent builder

- `inputs-v1.json` binds the runner and Go versions to upstream archive SHA-256 values, the Noble amd64 cloud image to its SHA-256, and the public Docker preloads to complete `docker.io/...@sha256:...` references. To renew them, take the runner's hash from its GitHub release, Go's from `https://go.dev/dl/?mode=json`, Ubuntu's from the signed `SHA256SUMS` of a **dated** release directory (`gpgv` with Ubuntu's cloud image keyring; change `RUNNER_UBUNTU` in `images/build.py` with it), and each index digest from Docker Hub. The current pins are the runner 2.339.1, Go 1.27.5, Ubuntu release 20261213, and on 31 December 2026 `alpine:3.23`, `debian:trixie-slim`, `golang:1.27`, `node:24-slim`, `python:3.14-slim`, `ubuntu:24.04` and `moby/buildkit:buildx-stable-1`. GitHub stops giving jobs to an old runner version, so renew that pin with every image. No example digest belongs in the production file. Package-manager updates are **not** a reproducible apt snapshot: this is why the actual exported disk must also be verified.
- `builder-v1.json` stores only the SHA-256 of a separately reviewed, private builder policy file. Before enrollment, independently establish who controls the builder, that its repository is private, that it actually produces and signs the **build**, that the trust root and signing identity are correct, and that neither its signing service nor its verifier discloses private subjects to a public log. No such builder has been qualified. Do not create ordinary public GitHub build provenance merely for reading back an already-built artifact.
- The private `builder-policy.json` contains `repository` (an exact GitHub repository URL, not this public repository), `workflow` (`.github/workflows/<file>.yml`), immutable `repository_id` and `owner_id` strings, `runner_environment`, and `trusted_root_sha256`. Its expected identity is that exact workflow at `refs/heads/main`. These fields describe a supported **verification-result contract**, not a claim that an upstream private implementation exists. If the builder cannot produce the required evidence privately, stop here.

### 2. Package an already sanitized export offline

Use a private working directory **outside the checkout** under your account, mode `0700`; use `umask 077`. The source directory contains exactly the three sealed export files: `disk.qcow2`, `manifest.json`, `SHA256SUMS`. A generic OS image, partial receipt, wrong Ubuntu checksum, extra member, symlink, hardlink or changed bytes must fail. Do not package the raw build VM, mount a disk for this operation, or use the public image publisher.

```sh
python3 images/runner_release.py pack --stage "$PRIVATE/sealed" \
  --layout "$PRIVATE/new-oci-layout" > "$PRIVATE/package-receipt.json"
```

The layout is new, local and content-addressed. `index.json` is written last, after rechecking the disk and all layers. It contains the exact three-file artifact consumed by Template updates, the image source revision, and the reviewed input-file hash. The receipt identifies the **OCI manifest digest**; neither the disk digest nor the digest of `manifest.json` is interchangeable. An incomplete destination is not reusable. The tool does not push a tag or change package visibility. Private export, publication, storage qualifications and independent attestation must be provided externally; do not grant the public workflow additional permissions to do them.

### 3. Compare private readback, smoke evidence and build provenance

Release reviewers acquire these fixed filenames independently in a private directory. Keep credentials, raw evidence, attestation subjects, site configurations and transcripts out of this repository, CI artifacts, logs and public transparency services.

| File | Required evidence |
|---|---|
| `package-receipt.json`, `oci-manifest.json` | Local packaging receipt and raw **registry readback** of the exact OCI digest. The three pulled layers go in their own owner-only directory. |
| `registry-package.json` | Fresh registry/API observation of the exact organization-owned container package with `visibility: private`. A package that is new, missing or merely internal is insufficient. |
| `qualification.json`, `smoke-evidence.json` | Schema 1 receipt binds `package_receipt` byte identities, `store_types: ["lvmthin","zfspool"]`, `checks` (the closed set in `runner_release.CHECKS`, every value the boolean `true`), and `evidence_sha256` of the original private report. Review the actual two-store full and linked clone observations, timer, one dummy handoff, shutdown and absence of disks; a self-authored checks map alone proves nothing. |
| `builder-policy.json`, `trusted-root.json`, `verified-result.json` | In the **private** environment, verify the preexisting builder's signature over the immutable manifest using the enrolled trust root and exact issuer, certificate identity, repo and ref restrictions. Capture the resulting `gh attestation verify --format json` result, not an unsigned statement or a bundle containing an unverified certificate. The tool checks the result's repository IDs, trigger, commit, runner environment, exact subject and build dependencies. It does **not** perform signature verification, verify access to GitHub, or establish freshness from JSON. If verification cannot be done independently without public disclosure, do not propose a pin. |

```sh
python3 images/runner_release.py propose --private-evidence "$PRIVATE/review" \
  --readback "$PRIVATE/pulled-layers" --layout "$PRIVATE/readback-layout" \
  > "$PRIVATE/proposed-published-v1.json"
```

`propose` rebuilds the private layout from the pulled files, compares it to the original receipt, and checks the digest of the raw registry manifest. It never writes `published-v1.json`. Only a **separate, authorized source review** may copy the minimized output record there; if its digest or reference itself is not authorized for disclosure, keep it in a private downstream source build instead. The compiled portal accepts this one full OCI digest, without an approvals file, only while its input and builder commitments still match. Changing either closes the gate. This release review does not replace the importer’s per-site linked smoke or the runtime’s project, placement, network and S0–S4 admission checks.
