### Changed

- **Sandbox chart 0.2.4 pins a sandbox runtime that kills a command at its exec timeout** (refs #665,
  `deploy/charts/proxcloud-sandbox/values.yaml`, `Chart.yaml`; [charts README](deploy/charts/README.md)). `images.runtime`
  moves from the build of `d26edd2e` (`dev-d26edd2@sha256:cd4173be…`), which 0.1.0 to 0.2.3 pin and which lacks
  `sandbox-init -exec` (#674), to the build of `main` `e039f984`
  (`dev-e039f98@sha256:dc04231a62021431cb36b2ab1ce86dfa4c85a199798ae90da1ab656b631bd82d`, linux/amd64), whose scan
  before push found no blocking HIGH or CRITICAL. The tag and the digest were read back from the registry and match the
  build's push. Nothing else of the chart changes: every render is that of 0.2.3 but for the image line of
  `node-setup`'s init container, so the move from 0.2.3 rolls `node-setup` one node at a time with the same script and
  containerd config. 0.2.4 also carries 0.2.3's Role `proxcloud-sandbox-prepull` (mode shared), which `main` had not had
  yet. The chart is published from the tag `proxcloud-sandbox-v0.2.4` on `main` (2026-12-10, digest
  `sha256:66e36fa6968c77a0be743b3b09a9674f3656417581434f2066945ee819d71f4b`); no platform BOM pins it here yet: a BOM
  pin with that digest and `upgradeFrom` follows the forward merge of `release/v0.14`. Not run on a cluster.
