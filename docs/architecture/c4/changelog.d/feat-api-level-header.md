## 2026-12-29: API level header

**What changed:** The app router has one more middleware, right after authentication. It sets `X-Proxcloud-Api-Level`
on the answer to every authenticated caller. The level is a constant in `internal/server/server.go`. It goes up by
one with each change a client can depend on; `docs/api.md` lists what each level added.

**Why:** A client such as an infrastructure-as-code provider must know whether a site has the features it needs before
it writes anything. A project token cannot read the release, and a release name is a poor test for one feature.

**Diagrams updated:** none; `c3-components.md` names the middleware in the Routers row.
