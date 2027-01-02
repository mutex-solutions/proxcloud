### Fixed

- Network peering returns a retryable error when the firewall cannot be read. Conflicting rules and unresolved references, including missing firewall groups and IP sets, return a conflict instead. The API log identifies the provider and rule position without exposing rule contents to the customer.
- Platform CPU warnings explain failed Proxmox reads, and new-node tests show why network changes are paused.
- New-server installation keeps its approval and retries if a provider cannot be read just before inserting or booting the installer ISO.
