### Fixed

- **Admin API: paging through `GET /admin-api/v1/service_providers` ends** (#894, refs #890,
  `internal/platform/adminapi/serviceproviders.go`). The list applied the `marker` cursor to providers in the order the
  database returned them, not in id order, so a client that passed each `next_marker` back as `marker`, as the reference
  says, could get pages that repeated some providers and skipped others, each with a `next_marker`, without end. The
  list is now in id order, as the other Admin API lists are: following `next_marker` returns each provider once, and the
  last page has no `next_marker`. A client that read only the first page sees the providers in id order now. Checked
  with PostgreSQL (`TestServiceProviderPagingVisitsEachOnceInIDOrder`), which runs in the integration step of the CI job
  `go-test`.
