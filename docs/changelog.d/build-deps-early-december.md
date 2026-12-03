### Changed

- **Fifteen dependency updates (early December)**, the open Dependabot pull requests #535 to #549 taken together.
  Go modules: `github.com/aws/smithy-go` 1.28.10, `github.com/aws/aws-sdk-go-v2` 1.48.1 and its `credentials`
  1.21.4, `service/s3` 1.116.1 and `service/ecr` 1.69.1 (patch releases: smithy-go validates event stream lengths
  and decodes JSON blobs with fewer allocations; the others follow it); the module minimum stays `go 1.26.0`.
  Customer console (`web/client`): `react-router-dom` 7.18.7, `@stripe/stripe-js` 10.4.0, `@tailwindcss/vite`
  4.3.5, `shadcn` 4.23.1 and `@types/react` 19.3.3. Operator console (`web/admin`): `react-router-dom` 7.18.7,
  `@axe-core/playwright` 4.14.1, `shadcn` 4.23.1, `@types/react` 19.3.3 and `@types/node` 26.6.11. No package's
  licence changed; the packages new to a lockfile carry licences the lockfiles already hold (Apache-2.0,
  BlueOak-1.0.0), and no runtime minimum moved. What changes with them:
  - **The customer console's CSS is built by the same compiler as the operator console's.** With
    `@tailwindcss/vite` 4.3.5 the copy of `tailwindcss` 4.3.3 nested under it goes, and `web/client` compiles with
    `tailwindcss` 4.3.5 and `lightningcss` 1.33.0, as `web/admin` already does. The built CSS is 47 bytes smaller:
    `group-*` and `peer-*` variants are written `:is(:where(.group)… .class)` instead of
    `.class:is(:where(.group)… *)` (same specificity), `var(--x,)` becomes `var(--x, )`, and the `@supports` guard
    of the property fallbacks tests `margin-trim:block`. Screenshots: see the pull request.
  - **`react-router` 7.18.6 checks navigation targets**: a link, `navigate()` or redirect whose target resolves
    to another origin without being written as an explicit URL (`https://…`, `//…`) now throws "External
    navigation is not allowed". Neither console navigates the router to another origin (external links are
    plain `<a href>`; the operator console's docs page hands only `/docs` links to the router).
  - **`shadcn` 4.23.1 is the CLI only**: the `shadcn/tailwind.css` both consoles import is identical to the one
    of the previous versions. In `web/client` the CLI moves from `@modelcontextprotocol/sdk` 1.x to the MCP SDK 2
    packages `@modelcontextprotocol/server` and `@modelcontextprotocol/core`, as in `web/admin` already, and no
    longer pulls in `express`, `hono` and their dependencies (77 fewer packages in the lockfile); `minimatch` 11
    brings `@isaacs/nonrecursive-glob-match` to both consoles. `npm audit` goes from 6 moderate findings in
    `web/client` and 4 in `web/admin` to none; all of them were in the CLI's dependencies, none in the built
    console.
  - **`@axe-core/playwright` 4.14.1 brings `axe-core` 4.14.1** to the operator console's accessibility test
    (development only); `web/client` already had it. It declares Node >= 22.12.0; CI and the image build use
    24.22.2.
