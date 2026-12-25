### Upgrade notes

- **An update alone changes nothing on machines that run.** They keep their node image, and the images they have. If pods on one machine keep failing
  with exit code 139 or `exec format error` after a power loss, see
  [how to repair it](docs/managed-services.md#a-machine-with-broken-images-after-a-power-loss).

### Fixed

- **A machine that loses its power soon after it pulled an image no longer keeps a broken image**, on Kubernetes node images built from now on
  (`images/k8s-build-config.py`). containerd recorded the image as complete before its files were on the disk: on a test site the
  sidecars of the volume driver ended with exit code 139 from then on, and no volume could be attached. containerd now writes each layer to the
  disk first (`image_pull_with_sync_fs`), which costs a pull the time the disk needs. The build and the export of a node image refuse one whose containerd does not
  have the setting in force. The node images that are published stay as they are, and no release names a new one yet.
- **The k3s of a new seed has the same setting**, from the portal and from the installer. A seed made by the installer gets it with its next k3s upgrade
  as well. The portal's seed that runs already is not changed.
