### Upgrade notes

- **Custom roles that manage project members.** A role with `project:manage_members` that holds less than a project
  `OWNER` no longer gives, changes or removes the project role `OWNER`; it still adds and removes a project `MEMBER`. A
  project `OWNER` and an `OWNER` or `ADMIN` of the organization do it as before. Roles given earlier stay as they are:
  an organization with such a custom role should look through the owners of its projects once.

### Security

- **The project role `OWNER` takes all that it holds** (`internal/platform/project/policy.go`, `service.go`). Adding a
  project `OWNER`, changing a member to or from `OWNER` and removing an `OWNER` ask the caller for everything a project
  `OWNER` holds on the project, not for `project:manage_members` alone. Otherwise the answer is `403` with the missing
  permission in `errors.details`. The console's Members page offers the owner role only to those who may give it.

### Fixed

- **A project role taken away stays away** (`internal/platform/project/service.go`, `repo.go`). A change of the members
  and a move to another organization read and write the locked project, and a rename or a status change no longer writes
  the members it read earlier.
- **A project membership is `OWNER` or `MEMBER`.** `POST /api/v1/project/{id}/members` and
  `POST /api/v1/admin/projects/manage` store `MEMBER` when no role is given and answer `400` to any other name.
