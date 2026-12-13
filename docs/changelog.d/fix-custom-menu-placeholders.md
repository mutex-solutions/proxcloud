### Upgrade notes

- **The custom menu's URL placeholders: the list gains `billingProfile.email`, and all nine are now filled** (#919, refs
  #892, `internal/platform/admin/custommenu.go`, `web/client/src/pages/MorePage.tsx`). `GET
  /api/v1/admin/menu/placeholders` (the admin console's **Custom menu** page and the MCP tool `get_menu_placeholders`)
  answers `billingProfile: ["id", "name", "email"]`; it answered `["id", "name"]`. The client portal filled four of
  them, wherever they stood. It no longer fills a placeholder written in the scheme, the user part, the host name or the
  port of an item's URL: it stays as written, so the link shows the literal text there. For such an item, move the value
  into the path or the query, or write the host out.

### Fixed

- **Custom menu: the client portal fills in every URL placeholder the admin console offers** (#919, refs #892,
  `web/client/src/pages/MorePage.tsx`, `web/client/src/lib/menu-url-placeholders.json`,
  `internal/platform/admin/custommenu.go`, `.github/scripts/ci_changes.py`). The portal filled `{{project.id}}`,
  `{{user.email}}`, `{{billingProfile.id}}` and `{{billingProfile.email}}` only, so an item whose URL used
  `{{project.name}}`, `{{user.id}}`, `{{user.firstName}}`, `{{user.lastName}}` or `{{billingProfile.name}}` opened with
  that text in it. Each is now filled for the person who opens the item and the project they are in: `user.id` is the id
  the admin console shows for the user, the names are those of their account, and `billingProfile.name` is the contact's
  full name, else the company name, else the email, else the id. The billing values are those the project's members
  already read in the portal. Placeholders are filled in the path, the query and the fragment, each value URL-encoded; a
  placeholder without a value becomes nothing, and any other `{{…}}` stays as written. An item opens only when its URL
  starts with `http://` or `https://`, both as configured and once filled. An item waits only for the reads its URL
  uses, and opens when they have answered or failed (a failed read gives no value). A read that never answers keeps back
  only an item that uses it: the console's requests have no time limit, on this page as on the others. The API's list
  and the portal's list are one file now: `TestMenuURLPlaceholders` compares the API's answer with it, the portal's
  build fails when a name in it has no value in the portal, and a pull request that changes only that file runs the Go
  tests. The browser test `web/client/e2e/menu-placeholders.spec.ts` (every placeholder filled; the billing profile's
  name; the waits; values with `+`, `&`, `/`, `#`, `?`, a space, a quote and non-ASCII; an empty value; an unknown
  placeholder; the scheme and host left as written) runs in no CI job (the consoles' job runs `test:smoke` only): run it
  with `npx playwright test e2e/menu-placeholders.spec.ts` in `web/client`. Not verified on a lab.
- **Admin console: the Custom menu page shows the URL placeholders as they are typed** (#919, refs #892,
  `web/admin/src/pages/system/MenuPage.tsx`, `web/admin/src/mocks/fixtures/system.ts`). The list under **URL variables
  you can use** and the URL field's example showed `project.id`, which the portal leaves as plain text; they show
  `{{project.id}}`. The mock app answers the API's list and has an item that uses `{{project.id}}`. The browser test
  `web/admin/e2e/menu-placeholders.spec.ts` runs in no CI job: run it with `npx playwright test
  e2e/menu-placeholders.spec.ts` in `web/admin`.
- **Docs: the custom menu's fields and URL placeholders** (#919, refs #892,
  `web/admin/src/docs/content/platform-admin/settings/custom-menu.md`,
  `web/admin/src/docs/content/reference/mcp-server.md`, `internal/platform/mcp/tools_admin_platform.go`). The
  custom-menu page names the **Order** and **Render mode** fields (embedded by default; **Open in new window** for a
  site that refuses to be framed), says which URLs the portal opens, lists the nine placeholders with an example and
  where they are filled, and says that their values reach the configured site. The MCP page's admin toolset names
  `get_menu_placeholders`, and `create_menu_item` and `update_menu_item` give `renderMode` as `IFRAME` or
  `OPEN_NEW_WINDOW` (they said `NEW_TAB`, a value the console does not offer).
