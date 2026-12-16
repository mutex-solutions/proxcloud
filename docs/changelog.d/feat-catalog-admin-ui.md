### Added

- **The catalog decisions in the admin console** (#NNNN, `web/admin/src/components/TemplateCatalogPanel.tsx`,
  `src/pages/system/TemplateUpdatesPage.tsx`, `src/pages/setup/TemplatesStep.tsx`): the *Catalog* panel on
  Admin → System → Template updates decides the signed VM catalog for `admin:service:manage` — Approve,
  Reject and Reset decision per entry (the dialog shows package, family, variant, stability, the catalog
  serial and the trust hash; a `preview` entry needs the acknowledgement checkbox and posts
  `acknowledgePreview`; every decision posts the displayed snapshot — `serial`, the catalog `digest` and
  the row's `revision` — and shows the backend's message and code on a refusal), and **Reset serial…**
  (only while the status carries `recovery`) confirms the stored high-water mark, names the older
  verified digest and a reason for `POST …/catalog/serial/reset`. The success or a refusal refreshes
  the catalog query.
- **The preview acknowledgement at Publish** (#NNNN): the Publish dialog and Publish on all nodes
  offer the acknowledgement checkbox when the current catalog lists the package as `preview`; a
  409 `preview_not_acknowledged` keeps the Publish dialog open with the checkbox and the resend
  carries `acknowledgePreview`.
- **The upstream-withdrawal banners** (#NNNN): the panel lists the catalog's `withdrawn[]`
  (reason, since, advisory link) and a template row whose digest is on that list gets a banner
  with the reason and the advisory next to its existing **Withdraw** action — nothing withdraws
  automatically (decision D5). A `digest_withdrawn_upstream` refusal reads with its code and the
  publisher's reason, since and advisory (import, Publish on all nodes). The Platform setup step 5
  links to the catalog panel while the catalog holds undecided entries.