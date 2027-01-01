### Fixed

- Repository listings now share a short-lived registry catalog. Image deletion and cleanup still read the registry directly.
- Sandbox alias requests enforce the documented 19-entry limit before changing a template.
- Each member and service account can have up to 50 live registry tokens per project. Existing tokens remain usable and revocable, and build and cluster credentials are unchanged.
- The native Vault endpoint checks recorded sessions and workload logins before taking the project lock. When four requests already hold or wait for a binding's lock on a replica, additional requests within the rate limit queue without taking a lock connection. Slot and lock acquisition share a five-second deadline.
- DNS edits cap record sets per zone and values per set on PowerDNS and connected Cloudflare zones. Existing records remain readable, replaceable without further growth, and deletable.
