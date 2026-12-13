### Upgrade notes

- **"Publish on all nodes" without its provider answers `400`, where it answered `409`** (#907, refs #892,
  `internal/platform/admin/templatepublishall.go`). `GET /api/v1/admin/template-updates/publish-all` without `serviceId`
  or `digest`, and its POST without `serviceId`, answer `400` `confirm_digest` where they answered `409`
  `provider_missing`. A client that branched on that `409` for a missing value reads the `400`. No request that was
  accepted is refused, nothing stored changes, and the consoles always send both values.

### Fixed

- **Template updates: "Publish on all nodes" without its parameters says what is missing** (#907, refs #892,
  `internal/platform/admin/templatepublishall.go`, `docs/api.md`). `GET /api/v1/admin/template-updates/publish-all`
  without `serviceId` or `digest` (or with only spaces), and its POST without `serviceId`, looked up the empty provider
  and answered "The import's Proxmox provider no longer exists". The read now answers with a message that names what is
  missing ("Give the serviceId and the digest to read"), as the POST does for a missing value ("Give the serviceId and
  the package, and confirm the exact digest to publish"), after the permission check and before any provider lookup. The
  parameter names are case-sensitive. A request with every value is answered as before.
  `TestTemplateUpdatesPublishAllNeedsParameters` holds it. Not verified on a lab.
