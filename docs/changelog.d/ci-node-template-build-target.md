### Added

- **Kubernetes node templates: a dispatch can build on a second Proxmox cluster** (#706,
  `.github/workflows/k8s-node-templates.yml`). The optional `environment` input names a GitHub environment whose
  secrets replace the repository's for that build; a blank input is the build as it was, on the repository secrets.
  The name is checked in the first step and reaches no script as text. A named target runs in its own concurrency
  group, `vm-templates-<name>`, so it does not wait behind a build on the repository's cluster; with no name the
  group stays `vm-templates`, shared with the OS template workflow and the image export. Both jobs still ask for the
  one runner label `proxcloud-pve`: the two builds run at the same time only once a second runner carries it
  ([images/README.md](images/README.md), "A second build target"). No build was run with the input by this change.

### Fixed

- **Kubernetes node templates: the first build on a cluster started before the installer ISO was there** (#706,
  `images/k8s-node-template.sh`). The builder asked the node to download the ISO and went on without waiting, so a
  cluster that had never built that OS reached image-builder with no ISO, unless someone had put the file on the
  store by hand. It now waits for the download task (up to an hour) and requires the file on the ISO store before
  image-builder makes a VM; without the file the build stops and nothing is created. Checked against a fake Proxmox
  API; the test fails with the previous script.
