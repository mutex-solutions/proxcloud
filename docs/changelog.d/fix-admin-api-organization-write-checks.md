### Upgrade notes

- **Admin API: an organization needs a name** (#906, refs #889, `internal/platform/adminapi/organizations.go`). `POST
  /admin-api/v1/organizations` (and the MCP tool `create_organization`, which calls it) without `name`, or with an empty
  one or only spaces, and a `PUT /admin-api/v1/organizations/{id}` that sends such a `name`, answer `400 name is
  required`. Send a name.
- **Admin API: an organization's billing profile must exist** (#906, refs #889,
  `internal/platform/adminapi/organizations.go`). `POST /admin-api/v1/organizations` (and the MCP tool
  `create_organization`) and `PUT /admin-api/v1/organizations/{id}` with a `billing_profile_id` no billing profile has
  answer `404 Billing profile not found`, as `POST /projects` does. An empty `billing_profile_id` on the update still
  detaches.
- **Admin API: a member's role must exist in the organization** (#906, refs #889,
  `internal/platform/adminapi/organizations.go`). `POST /admin-api/v1/organizations/{id}/members` and `PUT
  /admin-api/v1/organizations/{id}/members/{sub}/role` answer `400 role is required` without `role`, and `400 No role
  named '<role>' in this organization` for a role that is not `OWNER`, `ADMIN`, `MEMBER` or a custom role of that
  organization (a custom role of another organization, or `BILLING` with no custom role of that name, included). A
  request refused before for its user or member (`404`, `409`) keeps that answer. Create the custom role first, or send
  a built-in one. No MCP tool calls these two routes.

### Fixed

- **Admin API: organization create and update and member writes check what they store** (#906, refs #889,
  `internal/platform/adminapi/organizations.go`, `internal/platform/org/membership.go`,
  `internal/platform/org/handler.go`, `internal/platform/org/invite.go`, `internal/platform/mcp/tools_admin.go`,
  `web/admin/src/docs/content/reference/organizations.md`). An organization could be stored with no name or pointing at
  a billing profile that does not exist (its projects then showed that id as their billing profile), and a member with
  no role or a role that grants nothing. Each is refused now before anything is written: a refused create adds no
  organization and no owner, a refused member write adds or changes no one. The role is checked after the user and
  member checks that were there, so their answers stay. A billing profile or role check that cannot read the database
  answers `400` asking to send the request again, logged, without the database's message. The role rule is the customer
  API's, moved to `org.Repo.RequireKnownRole` so the customer API and the Admin API use one. The MCP tool
  `create_organization` says its `billing_profile_id` must exist; no MCP tool updates an organization or writes a
  member. A valid request behaves as before. `TestAdminAPIOrganization*`
  (`test/integration/adminapi_organization_write_checks_test.go`) holds it. Not verified on a lab.
