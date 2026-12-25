### Added

- **Every third-party version the platform installs is compared with upstream every day, and a release waits for it**
  (`.github/scripts/bom_upstream.py`, `.github/workflows/bom-upstream.yml`, `deploy/platform/upstream-holds.json`). The
  check covers the platform BOM, the installer's `versions.yml`, what our charts install and the Compose file. One issue
  lists what is behind, since when, and the HIGH and CRITICAL fixes that are out for its images. The pull request and the
  tag of a release candidate or a release are refused while a component is behind without a reviewed reason that ends:
  after 30 days at most for a security fix, after 90 for anything else. Nothing changes on an installed site ([docs](docs/ci-release.md#upstream-versions-and-fixes)).

### Fixed

- **The scan gate reads that an image's operating system is out of support** (`.github/scripts/check_scan_report.py`). It
  looked for another spelling of the key than Trivy writes. The scan step before it already failed for such an image of
  ours.
