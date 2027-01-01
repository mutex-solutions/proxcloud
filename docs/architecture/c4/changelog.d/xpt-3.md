## 2026-12-31: Site reverse zones in PowerDNS

The API binds each managed reverse zone to a Proxmox public network and a PowerDNS provider. Site reverse zones use the shared DNS zone lock but do not provide certificate or automatic-name endings. The reverse-name job verifies upstream inventory and delegation, and compares provider changes with the last copied values before changing PTR sets. Provider changes and zone creation share a database lock so a referenced DNS server cannot disappear mid-setup.
