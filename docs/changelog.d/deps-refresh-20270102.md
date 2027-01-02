### Fixed

- **VPN app (Headscale).** The dashboard moves to Headplane 0.8.4. It fixes that an admin could make themselves owner
  (GHSA-j856-qcm2-p284), that every signed-in person received all auth keys (GHSA-5pp7-gqm9-w3w9), and that auditors and
  viewers could do more than their role allows (GHSA-mxj8-76rx-3rw7, GHSA-9gqw-6fr2-9c5q).
- **Console images** are built on nginx 1.30.9, with the security fixes of 1.30.8 and 1.30.9.
- **The `python` sandbox template** moves to the current build of the same Python 3.12.16, with the fixes of Debian for
  glibc, OpenSSL and zstd. A site gets it when its sandbox registry takes the image pins of this release.
- **Sandbox template sources.** npm and the DeepSeek Harness use tar 8.1.12 (GHSA-2h56-6pjq-xv8m, GHSA-4fq2-59rh-c7cw), and
  the harness also has fflate 0.8.4 (GHSA-px8p-9vwx-vf98). The `browser` template has filelock 4.2.12
  (GHSA-386w-3w6q-9c53). Sites get them with the next pins of the template images.
