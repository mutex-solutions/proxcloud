### Fixed

- A runner pool finishes its drain and can be deleted after the GitHub App was uninstalled while VMs existed. Before, the slots of registered VMs stayed held for ever, and with them the quota and the deletion of the project.
- A runner pool whose scale set was deleted at GitHub drains by itself, shows the reason `github_scale_set_removed`, and is no longer charged for standby. A resume makes a new scale set.
- Runner VMs are stopped at their deadline and deleted after the token, CA certificate or address of their Proxmox provider was changed, as long as it is the same cluster.
- An expired, unapproved or incomplete runner site record closes only its own provider at the next API start, not every provider in the file.
