### Upgrade notes

- **Security groups: a project is now limited to 10 groups and 100 rules, on every site, from the upgrade on.**
  Nothing is deleted or rewritten: a project that holds more keeps every group and rule, and is refused only the
  next group or rule (`409`), and an edit of a rule while it is above 100. Not counted: the project's `default`
  group, the group of each Kubernetes cluster, and the rules the platform wrote into them. Before the upgrade, list
  the projects near the numbers (the Proxmox node's `/etc/pve/firewall/cluster.fw` holds one `[group <id>]` section
  per group, with the project in its comment). To give a project or a whole provider other numbers, set
  `securityGroups` and `securityGroupRules` on the project's **Quota** tab or the provider's **Quota** tab in the
  admin console; the two keys never mean "unlimited", and setting only them on a project leaves its other limits on
  the provider's default.

### Added

- **Security groups: limits on a project's groups and rules.** Every project's security groups and their rules are
  kept in the one firewall file of the Proxmox cluster, and until now nothing bounded what one project wrote into
  it. A tenant's group create and `ADD_RULE` now count the project's own groups, and the rules in them, in Proxmox
  itself and under a lock per project that is held until the write is done, and answer `409` beyond the limit with
  nothing written, or `503` when the count cannot be read. The limits are two keys of the quota documents,
  `securityGroups` and `securityGroupRules`, resolved each by itself: the project's quota, else the provider's
  default quota, else 10 and 100; there is no unlimited, and the two keys do not turn a project's quota into a
  Proxmox quota (its other limits stay on the provider's default). What the platform makes is not counted and is
  never refused: a project's `default` group, a Kubernetes cluster's group, and their rules; a rule a tenant adds
  to one of those groups is counted with that group's rules. `UPDATE_RULE` is allowed at the limit and refused
  above it. Both admin quota forms and the MCP tools `set_project_quota` and `set_provider_default_quota` take the
  keys. A group's name (64 characters) and a rule's description (255) must be one line without control characters
  (`400`): both end as a comment in that file; Proxmox bounds neither a comment's length nor a group's display
  name, which lives in the comment. The numbers stay at 10 and 100 after the firewall size test on the lab (nested
  Proxmox VE 9.2, three nodes): a change was enforced on every node within 8.2 s at about 2,700 rules and set
  entries in the file, and the measured growth reaches 10 s at about 5,000, so there is no room to raise them.
  Tested against a fake Proxmox and PostgreSQL; nothing of it has run on a site.

- **Proxmox: one writer at a time for the cluster's firewall file, and its size on the provider page.** Every
  change to a group, a group's rules, the cluster's own rules, an IP set or an alias takes one lock of the whole
  cluster in Proxmox; on the lab four writers at once made 64 of 1,170 writes take over 2 s and 14 fail with
  `500 cfs-lock 'firewall-cluster' error: got lock request timeout`. The API now sends those writes one after the
  other per provider, whichever part of the product makes them (a tenant's rules, the isolation rules, sandbox and
  Kubernetes worker groups), and a write Proxmox refuses for that lock is sent again (three tries, a second
  apart); only then is the tenant told `409` "The firewall is busy with other changes. Try again in a moment". A
  group create met by it answered `502` before. The slot is per API process: two API replicas are two writers,
  and the retry covers what that costs. The provider's **Quota** tab in the admin console shows how many rules
  and set entries the file holds (every project's, the platform's and any made in Proxmox; read live on
  `GET /api/v1/admin/service/{id}/firewall-size`) and a warning above 5,000, the size at which the lab's measured
  growth reaches 10 s to enforce a change (measured up to about 2,700): to be measured again on a real cluster.
  After a rule add, edit or delete the API reads back only the group written to, not every group of the project:
  each rule list read costs in proportion to the file's size.

### Fixed

- **Security groups: a rule list that could not be read no longer empties the group's row.** The sync stored a group
  whose rule read failed with no rules, so the console showed a group that allows nothing while Proxmox went on
  enforcing its rules. The pass now ends with the error and the row keeps what it had.
