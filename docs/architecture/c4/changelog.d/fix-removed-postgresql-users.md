## 2026-12-31: a removed PostgreSQL user is locked out

**What changed:** A user that `MANAGE_ACCESS` removes from a PostgreSQL database stays in the Application's values as removed, without memberships and with a random password in its Secret, until CloudNativePG reports that the server has both. The new maintenance job `databaseUsers` (every minute) then takes the user out of the list, deletes the Secret, takes the login away with SQL and ends the open connections. The API lists and removes login roles that the portal does not manage.

**Why:** CloudNativePG leaves a role alone once it is out of the list, so a removed user kept its password and access.

**C4 updated:** `c3-components.md` (component DBaaS). No new container, table or chart version.
