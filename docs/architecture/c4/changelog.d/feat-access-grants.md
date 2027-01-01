## 2026-12-31: Organization and project access grant API

The project handler manages both scopes through the access store. Grant writes
hold the organization's membership lock and, for project grants, the project row.
The handler checks the actor's own permissions under those locks and commits the
change and its `ACCESS_GRANT` audit event in one PostgreSQL transaction. The
operator switch gates creation and replacement, not listing or revocation.
