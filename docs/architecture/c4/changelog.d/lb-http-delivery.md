## 2026-12-31: Guard tenant HTTP policy delivery

Single and paired appliances check stored HTTP policy before starting VMs and check the resolved HAProxy file and encoded request before comparing hashes or updating firewalls. Invalid or oversized configurations leave the last successful hashes intact and clear `converged`. Push failures retain their retry class without exposing guest or provider diagnostics.
