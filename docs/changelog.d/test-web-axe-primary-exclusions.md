### Changed

- **Tests: the axe checks of the Managed services, Platform setup and Functions pages now cover primary buttons**
  (`web/admin/e2e/{platform,platform-sandboxes,platform-functions,setup}.spec.ts`, `web/client/e2e/functions.spec.ts`,
  `web/client/e2e/a11y-audit.mjs`; tests only, no product code). #575 made primary buttons near-black on Blaze Orange
  and took the old white-on-orange exception out of both `e2e/a11y.spec.ts`. Six other axe helpers still excluded
  `button[class*="bg-primary"]`, and five of them also excluded `a[class*="bg-primary"]`. As a result, those pages
  could get a contrast regression on a primary button and the tests would not catch it. Those exclusions are gone.
  The specs pass as they are (14 client tests and 83 operator tests). With the primary text set back to white, 2
  client tests and 30 operator tests now fail on `color-contrast`. Before this change, all of them passed.
