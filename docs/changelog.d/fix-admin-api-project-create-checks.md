### Upgrade notes

- **`POST /admin-api/v1/projects` refuses a project without a name or an organization that exists, which it accepted
  with `200`** (#904, refs #889, `internal/platform/adminapi/projects.go`). A body whose `name` is missing, empty or
  only spaces is refused with `400 name is required`; one without `organization_id` with `400 organization_id is
  required`; one whose `organization_id` names no organization with `404 Organization not found`. Each stored a project
  before. The MCP tool `create_project` calls this route. A client sends a name and the id of an existing organization.
  Projects stored before the upgrade are not changed: in the projects list (`GET /admin-api/v1/projects`) one without a
  name has no `name`, one without an organization has no `organization_id`, and one of a missing organization has an
  `organization_id` that `GET /admin-api/v1/organizations/{id}` answers with `404`.

### Fixed

- **Admin API: a project create checks its name and its organization before it stores anything** (#904, refs #889,
  `internal/platform/adminapi/projects.go`, `internal/platform/mcp/tools_admin.go`,
  `web/admin/src/docs/content/reference/projects.md`). The route now answers as the upgrade note says, and stores
  nothing and calls no platform cloud for a refused request. The refusals come in this order: a malformed body, the
  name, the missing `organization_id`, `provision` with no platform cloud (`501`), the unknown organization, the unknown
  billing profile. A database failure while the organization is read answers `400 The project could not be created. Send
  the request again.` The reference page lists these answers and their order, and the MCP tool `create_project` says
  both fields are checked. The name is stored without its leading and trailing spaces. A valid create answers as before:
  `DISABLED`, no members, and the organization's billing profile as the effective one when the body leaves
  `billing_profile_id` out. Checked through the Admin API router against PostgreSQL
  (`TestAdminAPIProjectCreateNeedsItsOrganization`, `TestAdminAPIProjectCreateWithItsOrganization`,
  `TestAdminAPIProjectCreateRefusedNeverProvisions`, `test/integration/adminapi_project_create_checks_test.go`, in the
  integration step of the CI job `go-test`), reading the projects list back after each request. The name and
  organization refusals fail on the previous `main`, with and without a platform cloud; the other rows hold the order.
  Not verified on a lab.
