## 2026-11-30: a project's security groups and rules are limited (project API, no new element)

**What changed:** no component, container or route. One relation gains a step: "Project API to Proxmox VE" for a
tenant's security group create, `ADD_RULE` and `UPDATE_RULE` now reads the project's groups and their rule lists
before the write.

- `Handler.securityGroupLimited` (`internal/platform/project/cloud_quota_pve.go`): the count
  (`pve.Service.SecurityGroupUsage`, read from Proxmox, not from the cache rows) and the write run under a PostgreSQL
  advisory lock per project and provider (`cloud.Repo.DB`, `pgdoc.WithAdvisoryLock`). Over the limit: `409`, nothing
  written. Count or lock not to be had: `503`. An edit (`UPDATE_RULE`) is allowed at the limit and refused above it.
- `ExternalService.SecurityGroupLimit` and `SecurityGroupQuotaKeys` (`internal/platform/externalservice/proxmox.go`):
  `securityGroups` and `securityGroupRules` in the project's quota and the provider's default quota, each key by
  itself, built-in 10 and 100, never unlimited. `hasPVEQuota` ignores the two keys, so a project holding only them
  keeps the provider's default for the rest. The admin quota route validates them; both admin quota forms and the
  two MCP tools name them.
- Not counted and never refused: what the platform makes through `pve.Service` (a project's `default` group, a
  cluster's `k8s-<id>` group, and their rules). A rule a tenant adds to one of those groups is counted with that
  group's rules.
- `sgText`: a group's name (64 characters) and a rule's description (255) are one line without control characters
  before they become a comment in Proxmox.
- `SecurityGroupSyncProvider.List` returns the error of a rule list it could not read. It stored the group with no
  rules.
- Tests: integration `TestSecurityGroupLimit*`, `TestSecurityGroupTextCannotBreakTheSharedFile`,
  `TestSecurityGroupSyncKeepsRulesOnAFailedRead` (PostgreSQL and a fake Proxmox); unit `TestSecurityGroupLimit`,
  `TestPVEQuotaLimits`, `TestValidateProjectQuota`.
- `docs/api.md`, `docs/cloud-integration.md`, the admin guide "Connecting a Proxmox VE Cluster".

**Why:** every project's groups and rules are kept in the one firewall file of the Proxmox cluster, and nothing
bounded what one project wrote into it. This is the first change of the firewall work of v0.14.0, ahead of rules that
name a group, which add more to that file. The limits are on by default because a limit that is off protects nobody.
The size test on the lab kept the numbers (entry above).

**Diagrams updated:** none; no element of C1 to C3 moves.
