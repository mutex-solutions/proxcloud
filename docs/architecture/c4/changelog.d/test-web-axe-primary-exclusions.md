## 2026-12-03: the axe helpers of the console e2e specs no longer skip primary buttons (refs #575, tests only, no new element)

**What changed:** no container, component, relation or behaviour of the product.

- `web/admin/e2e/{platform,platform-sandboxes,platform-functions,setup}.spec.ts`, `web/client/e2e/functions.spec.ts`,
  `web/client/e2e/a11y-audit.mjs`: the `.exclude('button[class*="bg-primary"]')` and
  `.exclude('a[class*="bg-primary"]')` calls are removed from their axe checks.

**Why:** #575 made primary buttons near-black on Blaze Orange (5.9:1) and removed the white-on-orange exception
from both `e2e/a11y.spec.ts`. These six helpers kept it, so a primary button whose contrast regressed would still
pass on the Managed services, Platform setup and Functions pages.
