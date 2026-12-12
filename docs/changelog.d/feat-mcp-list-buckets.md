### Added

- **Customer MCP: `list_buckets`** lists the project's cached bucket resources, up to 50 at a time. Pass
  `paging.nextMarker` as `after` for the next page. This uses the same project read permission as the console;
  it does not enumerate objects, fetch credentials or make changes to storage.
