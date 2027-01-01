### Fixed

- Split installs defer the sandbox entry until the EVPN zone exists, without blocking Proxmox provider registration. Manual sandbox setup waits for the controller only after worker fencing is configured.
- Installer preflight rejects a native Vault listener unless managed services are enabled. Installer retries keep secrets from successful Proxmox token mints and finish growing new VM boot disks before setting cloud-init.
- The Helm rollback runbook checks the previous chart with the retained migration values before taking the API offline. Compose supports database passwords containing SQL or URL punctuation by quoting the Keycloak password as a SQL literal and keeping the portal password out of its database URL.
