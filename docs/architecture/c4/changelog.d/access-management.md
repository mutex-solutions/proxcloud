## 2026-12-31: Access grants, groups and workload identity

The platform configuration stores two switches, both off: access grants and
workload identity. The project initializer and the organization answers report
them.

**Decision.** `rbac.Decide` adds cloud permissions from direct and group grants
without activating organization role patterns in an otherwise hidden project.
The new `access` store binds grants to the current membership and organization.
Delegation, project tokens, billing, members, service accounts, Vault, personal
sandbox keys and registry logins still use only rights held without a grant.
Routes that asked only whether somebody is in the project now ask through
`project.Service.GetProjectToView`, which also counts a grant; the project list
and the event stream do the same. The organization role `Basic` carries no
permission patterns, cannot open the organization's billing profile and is not
enrolled in projects.

**Management.** The project handler serves grants and groups, because only the
project policy can check a grant at a project. Each change holds the
organization's membership lock and, for a project, the project row, asks for the
actor's own right again and commits its audit event in the same transaction. The
switch gates creation and replacement, not listing or removal. Member removal,
project moves and deletion drop the related rows in their own transaction.

**Provider groups.** The SSO provisioner synchronizes mapped groups for members
who sign in through the organization's own provider. The token's group source
must match its session provider, and Keycloak's protected attribute for that
provider must confirm the values. `access_signins` holds the token issue time
and last authentication; reads stop counting a provider member after seven days.
Mapping a group, changing the groups claim, enabling the provider or verifying a
domain checks the actor's right to give the affected grants.

**Shared servers.** A separate view backed by the cloud inventory checks server
grants against the current project, organization and membership without opening
project routes. Power requests use the project action guards, Proxmox task
handling and audit path. Grant creation locks the project and then the server
row; every way to retire the row drops its grants in the same transaction, so a
replacement VM cannot inherit access by reusing a number or name.

**Workload identity.** `POST /api/v1/iam/token` is a new public route. It checks
the identity token of a pod or a GitHub Actions workflow against a row of
`workload_rules`. The managed cluster that the rule names confirms a pod with a
`TokenReview` over the pinned connection the portal already has. A workflow is
verified locally with the public signing keys of the fixed GitHub issuer, from
one bounded cache per API replica, and its rule is bound to the repository ID of
the first successful exchange. The project token is a normal row of
`access_tokens` for one hour, written with the audit event under the project
lock. Rules go with their account and project, and with a move to another
organization.

Before 0.19 is started again, a SQL script removes `Basic` memberships and their
access rows.
