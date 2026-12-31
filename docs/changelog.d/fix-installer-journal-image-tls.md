### Fixed

- The installer no longer writes credentials to the system journal. Its Proxmox token and, where used, the PowerDNS and
  TrueNAS API keys were in the journal of the hosts it ran on. Old entries stay: if other people can read that journal, or it
  is forwarded, replace these credentials ([docs/install.md](docs/install.md#credentials)).
- Template builds, the base template of the installer's management VMs and the image export now check the certificate of
  Proxmox before they send the token. The installer uses
  `pve.cluster_ca`, else the certificate that preflight pinned, and needs no new setting for a cluster it reaches by a node's
  own name or address. For the GitHub workflows and for direct calls of `images/build.py` and `images/k8s-node-template.sh`,
  set `PVE_CA_FILE` to the PEM file of the cluster CA on the machine that builds
  ([images/README.md](images/README.md#the-certificate-of-proxmox)). Without it, a build against a certificate that this
  machine does not trust stops.
