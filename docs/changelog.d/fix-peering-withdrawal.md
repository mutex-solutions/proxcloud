### Fixed

- Unrelated datacenter firewall aliases no longer keep network connections stuck in **Closing**. The portal checks before acceptance that existing firewall rules will not prevent removal. If a rule later blocks removal, the provider page shows its position so operators can review it.
