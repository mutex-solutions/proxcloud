### Changed

- **The daily security scan covers the newest release branch, and a chart version is never published twice with
  other content** (#754; `.github/workflows/security-scan.yml`, `.github/workflows/helm.yml`,
  `.github/scripts/publish_chart.sh`; CI only, no product code). Every push to a release branch runs the full scan,
  but GitHub runs a schedule on the default branch only: on a day with no push, a release branch got a scan with
  that day's vulnerability database only when someone started one by hand. The daily run of `main` now starts the
  same scan on the newest `release/vX.Y`; when it fails, it opens the issue of that branch.
  The five chart publish jobs skipped any chart version that was already published, whatever its content. Now they
  compare the published chart with the packaged one, file by file: the same content is still skipped, other content
  fails the job instead of passing without a word. A read of the registry that fails for another reason than "not
  found" fails the job too, where it used to push (GHCR moves a tag on push, so that push replaced the version).

  *Test.* `test_ci_gates.py`: the newest line is picked by version (`release/v0.15` over `release/v0.9`) and nothing
  is started without a line, with a fake `gh`; with a fake `helm`, a new version is pushed, the same content is
  skipped, other content and an unclear read fail and push nothing. With Helm 4.3.2 (the version CI installs) and
  `helm push` replaced by a log line, against GHCR: the published `proxcloud` 0.14.1, `proxcloud-platform` 0.1.4,
  `proxcloud-sandbox` 0.2.2, `database-cluster` 0.5.2 and `proxmox-kamaji-cluster` 0.1.20, each packaged again from
  its tag, are the same content; with one line added to a template the script fails with the diff; a version and a
  chart name that are not published are pushed.
