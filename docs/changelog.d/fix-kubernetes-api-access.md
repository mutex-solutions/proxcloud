### Fixed

- **Allowed API CIDRs** of a managed Kubernetes cluster: clearing the list now opens the API. Before, the page showed no restriction, but the old ranges stayed in force, and clients and nodes outside them were still blocked. For a cluster whose list was cleared with 0.20.0-rc.1, apply the empty list once more.
- **Rotate kubeconfig** no longer says that older files stop working. They do not: a rotation issues a new file, and the ones downloaded before it keep full access until the certificate in them expires. The dialog and the documents now say so, and what to do when a file has leaked.
