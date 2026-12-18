### Changed

- **The platform bill of materials moves to Kubernetes 1.36.8 and kube-vip v1.3.2**
  (`deploy/platform/platform-bom.yaml`, `installer/playbooks/group_vars/all/versions.yml`).
  `kubernetes.version` 1.36.6 to 1.36.8 with its node image
  `ubuntu-2604-k8s-1.36.8-20261216002352-6d27c72c6094`, `seed.k3s` `v1.36.6+k3s1` to `v1.36.8+k3s1` (binary
  sha256 `6f549a6b19f92a3626de9490ac63ae5286504e42de05aca58de85a7d95ac0ae8`; the install script is byte-identical
  to the 1.36.6 tag's) and `images.kubeVip` v0.8.9 to v1.3.2, which moves only together with the node image.
  Every upgrade to it replaces the platform cluster's machines and the seed's k3s, from every kept BOM (all on
  1.36.6 or 1.35.10). Because a move replaces machines, the pair gate lets no third-party chart move with it:
  the 12 kept BOMs that pin cert-manager v1.20.2 (0.8.0 to 0.10.1 and their candidates) are refused outright
  (`409 upgrade_refused` on both cert-manager rows: upgrade to a release that pins v1.21.3 first, e.g. 0.15.3,
  then to this one); the other 32, from 0.10.2-rc.1 to 0.15.3, already pin v1.21.3 and cert-manager stays where
  it is. The installer stays on v0.8.9 for its services cluster's static pod (its
  pin the chart default renders and its own test compares) and on 1.35.10 for k3s and `services.k8s_version`;
  the chart `proxmox-kamaji-cluster` is not bumped, the platform render passes the BOM's kube-vip image, and
  `TestBOMMatchesInstallerVersions` no longer compares `kube_vip` with the BOM's tag. The drill of the
  control-plane roll with kube-vip v1.3.2 and the VIP failover measured gates the release
  ([docs/managed-services.md](docs/managed-services.md#upgrade-to-kubernetes-1368)).
