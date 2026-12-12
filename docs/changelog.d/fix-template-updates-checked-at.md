### Fixed

- **Template updates: a list served from the two-minute cache says when GitHub was asked** (#908, refs #892,
  `internal/templateupdates/service.go`, `web/admin/src/docs/content/platform-admin/cloud/template-updates.md`). The
  `checkedAt` of `GET /api/v1/admin/template-updates` was the time of each answer, so the page said "Checked just now"
  for a cached list. A cached answer now carries the time of the GitHub call it came from; **Check now**, a change in
  the sandbox templates the providers use, or an expired cache ask GitHub again and answer the time of that call.
  `TestDiscoverCachedListKeepsCheckedAt` (unit step of the CI job `go-test`) holds it. Not verified on a lab.
