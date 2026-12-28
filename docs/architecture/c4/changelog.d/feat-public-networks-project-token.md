## 2026-12-29: public networks readable by a project token

**What changed:** The route gate for project tokens (`pkg/auth/projecttoken.go`) lets
`GET /project/{id}/public-networks` through at the `read` level. For a token the handler checks
`project:cloud_resource:read`, like the other cloud reads. For a person signed in it still checks only that the person
can see the project. The API level is 3.

**Why:** Attaching a server to a public network needs the network's id, and a client that works with a token had no
way to read it. A token has no plain project visibility, so the old check answered `404` to every token.

**Diagrams updated:** none.
