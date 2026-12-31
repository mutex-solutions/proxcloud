### Fixed

- Proxmox tenant load balancer creates now return a build row immediately and resume after an API restart. Paired creates retain their public VIP and completed appliance when building the missing one. Failed builds release the unfinished appliance’s verified holds, and build refusals show their reason on the row.
