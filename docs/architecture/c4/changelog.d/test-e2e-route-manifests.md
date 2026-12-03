## 2026-12-02: the consoles' route manifests match their routers (#617, no new element)

**What changed:** no container, component, relation or key flow. Test and mock code of `web/client` and `web/admin`:
the route manifests `e2e/routes.ts` list exactly the routes of `src/App.tsx`, a new `e2e/route-manifest.spec.ts` in
each console checks that, and the client mock (`src/mocks/handlers/people.ts`) answers
`GET /organizations/{id}/sso`. One layout class in the client's `SsoPage.tsx`, and a text color on the
connection-failed overlays of `ServerConsolePage.tsx`.

**Why:** eight client entries named routes that no longer exist and fell to the catch-all (the dashboard), and ten
pages of the two consoles had no entry, so the screenshot and accessibility suites checked the dashboard nine times
and never opened those pages.

**Diagrams updated:** none.
