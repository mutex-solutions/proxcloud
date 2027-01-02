# Security Policy

For deployment guidance, see the [security model](docs/security-model.md): tenant isolation,
Proxmox firewall requirements and sandbox placement.

## Reporting a vulnerability

Use [GitHub Issues](https://github.com/mutex-solutions/proxcloud/issues/new/choose)
for ordinary bugs and support requests.

**For a suspected security vulnerability, use GitHub's private vulnerability
reporting**: [Report a vulnerability](https://github.com/mutex-solutions/proxcloud/security/advisories/new)
on the repository's Security tab. Only you and the maintainers see the report.
Give the affected component and version/commit, the impact, reproduction steps
and a suggested remediation if you have one. If you cannot use that form, write to
the project's security contact, [admin@mutex.solutions](mailto:admin@mutex.solutions).

**Do not post exploit steps, a proof of concept, credentials/tokens, private
endpoints, customer data, database dumps or unredacted logs in a public issue.**
If you already exposed a credential, revoke/rotate it immediately; deleting an
issue does not revoke a secret or erase copies.

A weakness in the CI, the workflows or the build runners (for example a way for a pull
request to reach a self-hosted runner or a secret) is a security report and goes the
same private way.

We will acknowledge your report, keep you updated on our assessment, and
coordinate a disclosure timeline with you. Please give us a reasonable window to
release a fix before any public disclosure.

## How a security fix is handled

- Report it as described above, against the current stable release.
- The fix for the current release is a pull request into its release branch
  (`release/v0.19`), not into `main`. Someone other than its author reviews and merges
  it, with the checks green against that branch.
- It ships in the next patch release, which is tagged on that branch. The branch is
  merged into `main`, so the next minor holds the fix too.
- Only the newest minor gets fixes. For an older release the fix is the upgrade to the
  current one.
- The fix is an ordinary public pull request: it is visible before the patch release
  that ships it is tagged.

The branch rules are in [CONTRIBUTING.md](CONTRIBUTING.md#release-branches).

## Thanks

These people reported a security fault in private and gave us time to fix it. Thank you.

| Release | Reporter | Report |
|---|---|---|
| `v0.19.1` | [@ooclaar](https://github.com/ooclaar) | A role that only manages project members could give the project role `OWNER` |
| `v0.19.1` | [@ucsurf](https://github.com/ucsurf) | The same fault with project owners |
| `v0.19.1` | [@ntl-l4nc3r](https://github.com/ntl-l4nc3r) | The same fault with project owners |
| `v0.19.1` | [@karlbrown87](https://github.com/karlbrown87) | The identity provider of an organization could be changed behind linked accounts |
| `v0.19.1` | [@karlbrown87](https://github.com/karlbrown87) | Customer servers could reach every port of the Proxmox node on their gateway address in `simple` zones |
| `v0.19.1` | [@karlbrown87](https://github.com/karlbrown87) | OIDC values of a managed Kubernetes cluster could add objects to its manifests |
| `v0.19.1` | [@karlbrown87](https://github.com/karlbrown87) | All managed databases on the installer's object store shared one backup key |
| `v0.19.1` | [@karlbrown87](https://github.com/karlbrown87) | A restore with a deleted security group could stop firewall changes on a node |

To be on this list, report a fault as described under [Reporting a vulnerability](#reporting-a-vulnerability). Tell us if you do not want to be named.

## Supported versions

ProxCloud is under active development. `v0.19.1` is the current stable release;
its tag publishes the app images and chart. Fixes for it land on its release branch,
`release/v0.19`, ship in a patch release and reach `main` by a merge of that branch;
only the newest minor gets fixes. There is no support SLA, and live installer and
split/managed-service acceptance have not been performed for this release. Evaluate
the exact tagged commit or a reviewed commit with successful checks, not an assumed
`latest` image tag, and verify that the published artifacts are pullable before
relying on them.

| Version / source | Status |
|------------------|--------|
| `v0.19.1` | Current stable release; report issues against it; fixes land on `release/v0.19` and ship in a patch release; no SLA |
| `release/v0.19` | The branch of the current release: `v0.19.1` plus the work of the next release; not a release until tagged; no SLA |
| Current `main` | Development of the next minor; a fix of the current release arrives by the merge of its branch; no stable support/SLA promise |
| `v0.20.0-rc.1` | Release candidate of `v0.20.0`, for a test site; not for production and not supported; use `v0.19.1` |
| `v0.19.0-rc.2` | Release candidate of `v0.19.0`, replaced by `v0.19.0`, which has its code; not supported; use `v0.19.1` |
| `v0.19.0-rc.1` | First release candidate of `v0.19.0`, without the fixes of #1514 to #1517; not supported; use `v0.19.1` |
| `v0.18.0-rc.1` | Release candidate of `v0.18.0`, replaced by `v0.18.0`, which has its code; not supported; use `v0.19.1` |
| `v0.17.0-rc.1` | Release candidate of `v0.17.0`, replaced by `v0.17.0`, which has its code; not supported; use `v0.19.1` |
| `v0.19.0` | Previous stable release; upgrade to `v0.19.1` (see the changelog) |
| `release/v0.18` | The branch of `v0.18`; ended with `v0.19.0`: it takes no more fixes; upgrade to `v0.19.1` |
| `release/v0.17` | The branch of `v0.17`; ended with `v0.18.0`: it takes no more fixes; upgrade to `v0.19.1` |
| `release/v0.16` | The branch of `v0.16`; ended with `v0.17.0`: it takes no more fixes; upgrade to `v0.19.1` |
| `release/v0.15` | The branch of `v0.15`; ended with `v0.15.3`: it takes no more fixes; upgrade to `v0.19.1` |
| `release/v0.14` | The branch of `v0.14`; ended with `v0.15.0`: it takes no more fixes; upgrade to `v0.19.1` |
| `v0.5.0`, `v0.5.1`, `v0.5.2`, `v0.6.0`, `v0.7.0`, `v0.8.0`, `v0.8.1`, `v0.8.2`, `v0.9.0`, `v0.9.1`, `v0.10.0`, `v0.10.1`, `v0.10.2`, `v0.11.0`, `v0.11.1`, `v0.12.0`, `v0.13.0`, `v0.14.0`, `v0.14.1`, `v0.14.2`, `v0.14.3`, `v0.15.0`, `v0.15.1`, `v0.15.2`, `v0.15.3`, `v0.16.0`, `v0.16.1`, `v0.17.0`, `v0.17.1`, `v0.18.0`, `v0.18.1` | Older stable releases; no stated backport support; upgrade to `v0.19.1` |
| `v0.4.0` | Older stable release; no stated backport support; upgrade to `v0.19.1` (breaking API changes since `v0.4.0`, see the changelog) |
| `v0.4.0-rc.1`, `v0.7.0-rc.1`, `v0.9.0-rc.1`, `v0.9.0-rc.2`, `v0.10.0-rc.1`, `v0.10.1-rc.1`, `v0.10.1-rc.2`, `v0.10.2-rc.1`, `v0.11.0-rc.1`, `v0.11.0-rc.2`, `v0.11.1-rc.1`, `v0.11.1-rc.2`, `v0.11.1-rc.3`, `v0.11.1-rc.4`, `v0.11.1-rc.5`, `v0.12.0-rc.1`, `v0.12.0-rc.2`, `v0.12.0-rc.3`, `v0.13.0-rc.1`, `v0.13.0-rc.2`, `v0.14.0-rc.1`, `v0.14.1-rc.1`, `v0.15.0-rc.1`, `v0.15.0-rc.2`, `v0.15.2-rc.1`, `v0.15.3-rc.1`, `v0.16.0-rc.1` | Superseded prereleases; upgrade to `v0.19.1` (`v0.16.0-rc.1` has the code of `v0.16.0` before the post-tag pull requests #1076, #1081 and #1084; `v0.15.3-rc.1` has the code of `v0.15.3`; `v0.15.2-rc.1` has the code of `v0.15.2`; `v0.15.0-rc.2` has the code of `v0.15.0`; `v0.15.0-rc.1` lacks the Go 1.27.5 fix of #866) |
| Older / untagged downstream builds | No stated backport support; report the exact commit |

Every tag from `v0.4.0-rc.1` to `v0.6.0` mounts the unauthenticated job triggers
(`POST /debug/*`) on the API's management port whenever the job scheduler is on.
`v0.7.0` mounts them only with the debug triggers setting; see the Security entry
of the [changelog](CHANGELOG.md) for what was affected and how to migrate.

Unfixed HIGH/CRITICAL findings in shipped images are tracked by the security-scan
gate until **2027-03-12**, after which they block again; the GPU/CUDA template is
not scanned. The default `python` sandbox template, a public image pinned and run
as is, is scanned only as a report-only base: none of its findings blocks, with or
without a fixed version, before or after that date (on 2026-11-15 it had 2 HIGH
zlib findings with a fixed version and 47 without). The date moved from 2026-12-12
after the [review of 2026-11-15](docs/security-unfixed-review.md), which records
what was and was not checked. The gate has no exception for any finding. Two old
parts are replaced when the sandbox templates and the controlled base prototype are
built, until a release of pip or npm brings a fixed one: in each pip 26.3 that a
Dockerfile there installs, the part of setuptools 70.3.0 (CVE-2025-47273) with the
one of setuptools 81.0.0 (`deploy/templates/common/pip-vendored-setuptools.py`), and
in npm, `tar` 7.5.22 with `tar` 8.1.12 (`deploy/templates/common/npm-tar8/`,
[#611](https://github.com/mutex-solutions/proxcloud/issues/611)). Other copies of pip
stay as their publishers made them, with the part of setuptools 70.3.0 or older, and
the scan does not list it: the pip 25.0.1 of the `python` template, the pip of Ubuntu
in `browser` and `desktop`, a package cache in `code-interpreter-gpu`, and the pip
wheels that Python and virtualenv put into a new environment, also without a network.
The vulnerable function is not in the part that pip bundles.

See [release readiness](docs/release-readiness.md) for validation limits.

## Handling secrets and configuration

- **Never commit secret values.** Credentials, encryption keys, OIDC client
  secrets, Stripe keys, and Proxmox API tokens are supplied at runtime via
  environment variables or Kubernetes Secrets — not source.
- Deployment value overlays that may carry secrets are already excluded by
  `.gitignore` (the local value-overlay files under `deploy/` listed there). The
  tracked `deploy/charts/proxcloud/values.yaml` holds secret-free chart defaults — keep it
  that way.
- Sensitive config values can be encrypted at rest using the built-in
  `pkg/textcrypt` support and decrypted with a key injected at runtime
  (`PROXCLOUD_ENCRYPTION_DEFAULT_KEY`); the key itself must never be committed.
- The operator API (`/admin-api/v1`) accepts configured OIDC credentials or
  SigV4-signed requests; treat HMAC key pairs and bearer credentials as secrets and
  rotate/revoke leaked credentials immediately.
- Actions variables are not secret-masked. The privileged template workflows read
  cluster settings from the **secrets of a GitHub environment** that only `main` may use, and
  no secret is kept at repository level ([permissions and secrets](docs/ci-release.md#permissions-and-secrets));
  see the placeholder-only
  [.github/pve-actions.env.example](.github/pve-actions.env.example). Secrets masking
  is best-effort and does not sanitize artifact contents or transformed output.
- Public-PR code must not run on a persistent runner with PVE credentials or
  production network access. Runner labels and two users/containers on one host are
  not a security boundary. Restrict privileged workflows to reviewed trusted code;
  prefer a separate private operations repository for that trust domain.

If you find a committed secret, treat it as compromised: revoke/rotate it first,
then report it privately as described above without reposting the secret in an
issue.
