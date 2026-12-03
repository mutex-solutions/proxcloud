### Fixed

- **The consoles' screenshot and accessibility suites open every page of the router, each once**
  (#617, `web/client/e2e/routes.ts`, `web/admin/e2e/routes.ts`). The route manifests that drive both suites had
  drifted from `src/App.tsx`. Eight client entries (`server-groups`, `shares`, `routers`, `ports`, `floating-ips`,
  `dns/res-dns-zone-001`, `stacks`, `secrets`) are not routes: the catch-all sent them to the dashboard, so the
  dashboard was checked nine times and those names stood for nothing. The client manifest missed sandboxes,
  databases and a database, a load balancer, file shares, a server's console and `/join/:token`; the operator
  manifest missed `/onboarding`, template updates, Proxmox flavors and single sign-on. The dead entries are gone,
  the missing routes have entries with mock fixture ids, and an entry the router redirects on purpose (`/`, a
  project, `/billing`, `/onboarding`) names its target and is left out of the matrices. The client mock answers
  `GET /organizations/{id}/sso`, so the organization's single sign-on page renders instead of
  `["org-sso","org-acme"] data is undefined`. A new spec in each console, `e2e/route-manifest.spec.ts`, fails when
  a `<Route path>` of `src/App.tsx` has no entry, when an entry ends on another path than the one it names, and when
  a page shows `data is undefined`. On the previous `main` it fails 11 client tests and 2 operator tests.
- **Customer console: the organization's single sign-on page no longer scrolls sideways on a phone**
  (#617, `web/client/src/pages/org/SsoPage.tsx`). The redirect URI and metadata URL rows took the width of the URL;
  they now truncate it, as they do on a desktop. Found by the screenshot suite once the page rendered in it.
- **Customer console: the message over a server console that failed to connect is readable in the light theme**
  (#617, `web/client/src/pages/servers/ServerConsolePage.tsx`). The VNC and serial overlays are black in both themes,
  and their message used the theme's muted text color, which fails the WCAG AA contrast ratio there in the light
  theme. It is now a fixed light color. Found by the accessibility suite once the console page had an entry.
