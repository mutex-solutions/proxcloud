### Fixed

- **Customer console: links to a section of a guide** (#1151). Fourteen links in the in-app guides named a heading that
  had no id, so they went nowhere. Every heading of a guide now has the id GitHub gives it, repeated headings included,
  and a guide URL with a fragment opens at that heading. `web/client/src/pages/docs/DocsPage.tsx`,
  `web/client/src/lib/heading-ids.ts`.
