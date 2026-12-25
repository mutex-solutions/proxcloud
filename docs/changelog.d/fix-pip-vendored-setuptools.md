### Security

- **The pip 26.3 that the sandbox templates install no longer holds code of setuptools 70.3.0** (CVE-2025-47273, high,
  fixed in 78.1.1), and the scan gate's exception for it, which was to end on 2026-12-31, is removed. No release of pip
  bundles a fixed one yet (26.3.1 is the newest), so `deploy/templates/common/pip-vendored-setuptools.py` puts
  `pkg_resources` of setuptools 81.0.0 (pinned sha256) into the installed pip when an image is built, with the import
  changes that pip makes itself, and corrects pip's SBOM, `vendor.txt` and `RECORD` to that version. This concerns
  `base` and the templates built on it (`amp`, `claude`, `codex`, `gemini`, `mcp-gateway`, `opencode`), `browser`,
  `code-interpreter`, `code-interpreter-gpu` and the controlled base prototype. pip and pip-tools work as before. The
  vulnerable function itself was never in pip.
  - The gate (`.github/scripts/check_scan_report.py`) has no exception for any finding now, and the security comment of
    a pull request has no column for one.
  - **Other copies of pip are unchanged**, and the scan does not list the old part in them. `python` keeps its pin, a
    public image with pip 25.0.1 and the 70.3.0 part. `browser` and `desktop` keep the pip of Ubuntu, and
    `code-interpreter-gpu` a package cache with pip 25.2. The pip wheels that Python and virtualenv keep for new
    environments are the published ones: an environment made in a sandbox, also without a network, gets pip with its
    own old copy, and so does a pip that a user installs.
  - **The template images a site runs do not change with this.** They are published from `main`; the images that
    `deploy/templates/images.yaml` pins hold the old part until a later pull request pins images built from this
    recipe. Until its templates move, a site runs the images it has, and nothing stops working on 2026-12-31.
  - **After an update to a release with the new pins**, the templates move like this. On a site that the installer set
    up with a sandbox registry, `make upgrade` copies and pre-pulls the new images, and the portal then moves the
    templates where the sandbox provider has `imageAdoption` `on` (the default there). On such a site without a sandbox
    registry (the default of the installer), the templates keep their images until an operator puts the new reference of
    `images.yaml` into each template. On a platform that the portal installed, the next apply pre-pulls `base` and
    `code-interpreter`; their templates move only with `imageAdoption` `on` at the sandbox provider and the scheduler
    on, or by an edit, and `mcp-gateway` only by an edit.
  - Sandboxes that are already running keep their image. A template that a customer built on an older `base` keeps the
    old pip until it is built again.
