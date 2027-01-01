### Fixed

- PostgreSQL options now show `FAILED` when an instance cannot pull a package image during bootstrap. You can remove a new option that never started, even on a single instance. After the change reaches the cluster, the next services sync replaces the stuck pod without deleting its data volume.
- New Vault events in the organization audit log and its exports show the person's name or application login name when the actor is known. Existing events are unchanged.
