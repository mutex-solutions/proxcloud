### Fixed

- **The Admin API reference for bills states the values the API returns** (#903, refs #890,
  `web/admin/src/docs/content/reference/bills.md`, `internal/platform/mcp/tools_admin.go`,
  `internal/platform/mcp/tools_admin_pricing.go`; text only). A bill's `status` is `OPEN`, `SENT` or `PAID`, not
  `INVOICED`; the `status` filter matches exactly, and any other value answers `200` with an empty list, not an error
  (the page and the `status` parameter of the MCP tool `list_bills` say so). An item's `resource_type` is the lower-case
  billing resource type (all fourteen listed), not upper case. The page also says that `attributes` are the values at
  the last charge that billed the item, that `amount` is not rounded while the bill is `OPEN` and is rounded to 2
  decimals once it is sent, that a sent bill can carry a `sandbox` item per project with no `resource_id`, and that
  `include_items` includes the items only for exactly `true`. The example answer is one the API gives. The MCP tool
  `create_price_plan_rule` names `kubernetes_cluster` and `database_cluster`, not `k8s` and `database`.
