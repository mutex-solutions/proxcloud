### Security

- **The clusterctl image and the VM export tool image build without a fixable HIGH finding again** (#700;
  `deploy/clusterctl/Dockerfile`, `images/vm_export/tools/Containerfile` and `packages.lock`; no product code). The
  `check` job of `clusterctl.yml` and of `vm-export-tools.yml` failed at the scan gate on every pull request that
  touched one of their files, and so would the next publication of either image.
  - **clusterctl image:** the base moves from `alpine:3.24.4` to `alpine:3.25.0`, by digest. The image installs no
    package, so busybox and OpenSSL are the base's: 3.24.4, the newest image of 3.24, holds busybox 1.37.0-r31
    (CVE-2026-140044) and OpenSSL 3.5.9-r0 (CVE-2026-107494, CVE-2026-124709); 3.25.0 holds busybox 1.38.0-r9 and
    OpenSSL 3.5.10-r0. The image version label becomes `v1.14.4-2`. clusterctl v1.14.4, kubectl v1.35.10 and the
    provider manifests are the same bytes as before.
  - **VM export tool image:** the Debian 12 base digest moves, and the snapshot from `20261114T000000Z` to
    `20261204T182445Z`: `libpam` 1.5.2-6+deb12u3 (CVE-2025-6020), `libtiff6` 4.5.0-6+deb12u5 (CVE-2026-12912,
    CVE-2026-52490), `zlib1g` 1:1.2.13.dfsg-1+deb12u1 (CVE-2026-85091), `zstd` and `libzstd1` 1.5.4+dfsg2-5+deb12u1
    (CVE-2026-124851), and the appliance kernel 6.1.192-3 (`linux-image-6.1.0-57-amd64`). No other package of the
    344 changes. The snapshot is the time of a finished run of `debian-security`: at `20261204T000000Z` the archive
    still answered with the index of the run before `libtiff6` 4.5.0-6+deb12u5.
  - **No published image changes with this.** The BOM still pins `proxcloud-clusterctl:v1.14.4-1`, which holds the
    three findings until a tag `proxcloud-clusterctl-v1.14.4-2` publishes the new image and a reviewed change pins
    it. `capsule.py` still pins the export tool image of November; the push run on `main` publishes the new one
    under a tag of its own, and a reviewed change pins it.

  *Test.* Both images built from this tree and scanned with the pinned Trivy 0.76.2 through
  `check_scan_report.py`: 0 blocking in each (330 tracked without a fix in the export tool image, as before);
  `smoke.sh` on the export tool image; the build-time proof of the clusterctl image (every provider resolves with
  no network). The same findings reappear on `alpine:3.25.0` when its package database is set back to the old
  versions, so the scanner reads that release.
