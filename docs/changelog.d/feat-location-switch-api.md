### Added

- Projects with several locations can switch between them below the project name. The dashboard shows usage at the
  selected location. Servers, volumes, networks and load balancers list and create there. Links remember the location,
  and the console asks before discarding changes to a form (`web/client/src/components/layout/AppShell.tsx`).
- The [project API](docs/api.md#project-locations) lists providers with location IDs and counts. Pass `location` to
  filter a resource list before paging. Rows with no active provider still appear in every location. Without the
  parameter the list still covers the whole project (`internal/platform/project/cloud_reads.go`).
