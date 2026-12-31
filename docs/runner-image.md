# GitHub runner image

`ubuntu-2404-runner` is Ubuntu 24.04 with GitHub's own runner, Go, Git, Docker (buildx, Compose) and a few public base images. It serves exactly one job and then powers off. The image is public software and is published like the other VM images; the VM catalog does not list it, because it is no OS for a customer's server.

**No image has been published yet.** The first digest goes here after the export workflow has run. Until then an operator has nothing to approve.

## Build, export, publish

1. [`vm-templates.yml`](../.github/workflows/vm-templates.yml) builds the template every week, together with the other scheduled images, and on dispatch with `os: ubuntu-2404-runner`. It leaves a template tagged `proxcloud;pc-runner-candidate`: no server can be made from it. The two newest stay on the node.
2. [`vm-artifact-export.yml`](../.github/workflows/vm-artifact-export.yml), dispatched with `variant: os`, `os: ubuntu-2404-runner` and the VMID of the newest candidate, sanitizes the disk, boots two clones, publishes `ghcr.io/mutex-solutions/proxcloud-vm-ubuntu-2404-runner` and attests it ([all steps](vm-artifact-publishing.md)). The run summary shows the digest.
3. An operator [approves that digest](github-runners.md#approve-the-image-and-the-site) and imports it on **System > Template updates**. A newer image changes nothing on a site until its digest is approved.

The build masks SSH in the image, so the export checks its two clones through the QEMU guest agent: the checks of every Ubuntu image, the image's own readiness check (`pc-runner-check`) and the runner version. Then each clone gets one dummy job, must show that it read it, and must power off. The export's Proxmox token needs `VM.GuestAgent.Unrestricted` on `/pool/pc-templates` for this, which the image role does not have by default:

```sh
pveum role modify ProxCloudImages --append 1 --privs "VM.GuestAgent.Unrestricted"
```

Without it the export stops with `pve_http_403` at the cold boot and cleans up. On Proxmox VE 8 `VM.Monitor`, which the role already has there, is enough.

## Renew the inputs

[`images/runner-release/inputs-v1.json`](../images/runner-release/inputs-v1.json) pins everything the build downloads outside apt: the runner and Go with the SHA-256 of their archives, the Ubuntu cloud image, and each Docker image as a complete `docker.io/…@sha256:…` reference. Take

- the runner's hash from its GitHub release,
- Go's from `https://go.dev/dl/?mode=json`,
- Ubuntu's from the signed `SHA256SUMS` of a **dated** release directory (`gpgv` with Ubuntu's cloud image keyring), and change `RUNNER_UBUNTU` in `images/build.py` with it,
- each index digest from Docker Hub.

The current pins are the runner 2.339.1, Go 1.27.5, Ubuntu release 20261213, and, as of 31 December 2026, `alpine:3.23`, `debian:trixie-slim`, `golang:1.27`, `node:24-slim`, `python:3.14-slim`, `ubuntu:24.04` and `moby/buildkit:buildx-stable-1`. GitHub stops giving jobs to an old runner version, so check that pin before every export. A weekly build takes the newest Ubuntu packages but not a newer runner. Build again after a change of the pins: the export refuses a template with another Ubuntu image or another runner version than the inputs name.

## Withdraw an image

Add the package and digest to [`images/vm_catalog/withdrawn.json`](../images/vm_catalog/withdrawn.json), as for every other image. A portal that has read the new catalog no longer offers, tests, publishes or uses that digest, even when it is approved.
