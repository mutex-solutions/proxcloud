### Added

- The CI security scan (`security-scan.yml`, job `base-images`) now scans the two image digests the
  standalone Ironic site package pins, `quay.io/metal3-io/ironic` and MariaDB, on every pull request
  that touches them and in the daily run. A pin that stops naming a linux/amd64 image fails the job;
  high and critical findings are reported. Of the engine image only the Python packages are scanned:
  Trivy does not read the OS (RPM) packages of its CentOS Stream 9. See
  [the site package guide](../ironic-packaging.md).
