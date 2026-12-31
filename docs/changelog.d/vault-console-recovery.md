### Added

- Managed Vault: the section **Managed Vault** of **System → Managed services** now handles three voters, recovery and the way out of service. You choose one or three voters at the preparation, see each voter with its machine, Proxmox host and health, and restart them after a chart change. You can open a recovery case from a snapshot, continue or abandon it, and see what was lost and which projects are in review. Before a Remove you take the Vault out of service and export it, or publish it again. Until now these steps needed the API.
