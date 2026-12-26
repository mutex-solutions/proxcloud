### Upgrade notes

- Upgrades leave peer fences unchanged. With several Proxmox providers, check [stage 60](docs/install.md#proxmox-endpoints-and-cluster-ca-stage-60) and review **Peer fence** at each location before routing between them. With one provider, no action is needed.

### Added

- **Test connection** and the provider and managed-services pages show peer addresses tenants may reach and explain skipped ranges. Check live public services, choose **Fence these addresses** and run a provider sync. Only an operator can replace or remove the list. On VLANs, enforce the same rules on the router. See [Several Proxmox clusters](docs/cloud-integration.md#several-proxmox-clusters).
