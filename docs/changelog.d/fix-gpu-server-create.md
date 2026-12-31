### Fixed

- **A server with a GPU can be created from an image again.** In v0.20.0-rc.1 every such create built the virtual machine and then
  failed: the machine ran and held its GPU, the customer saw "The server could not be created", and the hold on the GPU stayed.
  **If you ran v0.20.0-rc.1 with GPUs**: look for GPU servers in the state `ERROR` whose virtual machine runs in Proxmox VE. The holds are
  described in [GPU quota claims](docs/gpu-quota-claims.md).
- A new server knows the identity of its virtual machine at once. For up to 15 minutes after a create, its networks and security groups
  read as `unavailable`, and a delete with `ifNoBackups` or `ifServerUUID` (Terraform, Pulumi) was refused.
