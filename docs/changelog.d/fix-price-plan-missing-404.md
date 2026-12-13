### Upgrade notes

- **The rules, the resource types and the price adjustments of a price plan that does not exist answer `404`, where they
  answered `200`** (#910, refs #891, `internal/platform/admin/priceplan.go`,
  `internal/platform/admin/priceadjustmentrule.go`). This is for `GET /api/v1/admin/price-plan/{id}/rule`, `GET
  /api/v1/admin/price-plan/{id}/resource-types` and `GET /api/v1/admin/price-adjustment-rules/price-plan/{id}`, which
  answered no rules, the whole catalog and no adjustments for an id no plan has, and for `POST
  /api/v1/admin/price-adjustment-rules` with such a `pricePlanId`, which stored the adjustment. They now answer `404`
  with the message `Could not find price plan with id <id>`, the answer of `GET /api/v1/admin/price-plan/{id}`, and the
  create stores nothing. A client that wants the catalog without a plan reads `GET
  /api/v1/admin/price-plan/resource-types`. The operator console's plan page reads the rules and the adjustments next to
  the plan and shows the plan's `404`; it takes the catalog from the route without a plan. The MCP tools
  `list_price_plan_rules`, `list_price_adjustment_rules` and `create_price_adjustment_rule` pass the `404` on. No stored
  data changes, and nothing is to be done at the upgrade.

### Fixed

- **Reads and adjustments under a price plan that does not exist no longer act as if it were empty** (#910, refs #891,
  `internal/platform/admin/priceplan.go`, `internal/platform/admin/priceadjustmentrule.go`). The three reads and the
  adjustment create never looked the plan up. They now do, after the permission check (and, for the create, after the
  body's checks); for a plan that exists they answer as before. `TestPricePlanMissingReadsAnswer404`
  (`test/integration`) holds it and runs in the integration step of the CI job `go-test`. Not verified on a lab.
