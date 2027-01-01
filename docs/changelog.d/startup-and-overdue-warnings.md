### Fixed

- API replicas starting together on a new or restored database could exit with a PostgreSQL duplicate key error while creating the same missing index. Replicas now take turns creating document indexes and the Proxmox operation tables. Duplicate data still prevents a unique index from being built.
- Duplicate overdue warnings and unfinished resumes could count as notice of a later debt, so a customer could be suspended without a new warning. Billing now closes duplicate warnings on recovery and clears stale suspensions on active profiles that no longer owe the debt. Overlapping passes no longer open duplicate warnings.
- ISO recovery now starts after the API has set up Metal lease checks. The first pass could previously try to check a staged ISO while the store was still being set up.
