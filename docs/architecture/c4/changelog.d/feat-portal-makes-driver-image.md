## 2026-12-26: The portal adds the NVIDIA driver to an image

**What changed**
- New component "Images with the NVIDIA driver" in the API (`internal/templateupdates/nvidia*.go`): the external-effect job
  `templateupdate.nvidia/v1` with its own runner, its record in `templateNvidia`, and the admin routes `…/template-updates/nvidia`.
  It shares the provider's smoke-test lock with the smoke tests and drives its VMs with the smoke test's executor, which got two
  hooks for it (`Template`, `Then`) and one for both kinds (`Others`): with one static address, a job waits for the VM that a job
  of a dead process left running, whose lock is gone.
- New lock per provider, `templateupdate-nvidia-images:<service>`: deletes and publishes of these images, the look for newer plain
  images, and a save that changes `config.templates`. The publish also takes the lifecycle lock of the plain image's import.
- The API image has four scripts of `images/` in it (`images/embed.go`), the files that Packer and image-builder run. The network and cloud part of
  `images/k8s-build-cleanup.sh` moved into `images/k8s-node-cleanup.sh`, which both run.
- New relation, inside the site: a guest that the API started on the smoke-test network fetches packages from Ubuntu's archive and
  `nvidia.github.io`. The API itself opens no new connection.
- New provider key `config.nvidiaDriver.licence` (who confirmed NVIDIA's licence, and when), written by the dialog's call only.

**Why**
- A site that imports its images has no build machine, so the image slugs alone gave it nothing. The portal could already clone, boot, run
  commands in and test a template.
- One job of many minutes in the import runner would have made every import, and a platform run that waits for one, wait for it.

**Diagrams updated:** none; `c3-components.md` (new row) and `c2-containers.md` (row "VM template pipeline").

**Not verified:** on a Proxmox host; with a card.
