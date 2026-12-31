## 2026-12-31: branch list for the GitHub build source

**What:** the API has a customer-session route that lists the branches of one repository in the project's builds selection. It checks manage permission, the builds project list and the saved selection first, and only then mints the read token for that single repository. The Compose file passes the four GitHub Builds settings to the API container.

**Why:** the branch of a build source had to be typed by hand, and a Compose install could not switch the feature on.

**Diagrams updated:** none. The API already calls GitHub for branch heads and archives.
