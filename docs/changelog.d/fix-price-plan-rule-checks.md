### Upgrade notes

- **A price-plan rule needs a time unit the charge reads, a catalog resource type and an existing plan** (#915, refs
  #891, `internal/platform/admin/priceplan.go`, `internal/platform/mcp/tools_admin_pricing.go`). `POST` and `PUT` on
  `/api/v1/admin/price-plan/rule`, and the MCP tools `create_price_plan_rule` and `update_price_plan_rule`, answer `400
  Time unit must be one of minute, hour, month` for any other `timeUnit`, `Hour` included, and `400 Resource type must
  be one of instance, ...` for a `resourceType` that is in no letter case a type of `GET
  /api/v1/admin/price-plan/resource-types`. A type in another letter case is accepted and stored as listed. The create
  answers `404 Could not find price plan with id <id>` when `pricePlanId` names no plan. A refused request stores
  nothing. The update replaces the whole rule, so it always sends both fields. Stored rules are not changed. A rule
  stored with a time unit in another spelling (`Hour`, `day`) or with a type that is in no catalog has never been
  charged. Find them in the rules of each plan, one plan at a time (the plan's rules table in the console, or `GET
  /api/v1/admin/price-plan/{id}/rule`). A rule update through the API or `update_price_plan_rule` that sends the exact
  value corrects such a rule in place and keeps its id. A corrected minute or hour rule charges from the next pass of
  its time unit; when no other rule of that time unit priced the resource in the open cycle, that first pass also
  charges every minute or hour since the cycle's start, or since the resource's creation if later, up to the month cap.

### Fixed

- **A price-plan rule that could never be charged is refused** (#915, refs #891, `internal/platform/admin/priceplan.go`,
  `internal/platform/mcp/tools_admin_pricing.go`, `docs/billing.md`,
  `web/admin/src/docs/content/platform-admin/billing/price-plans.md`). The rule create and update checked only that the
  time unit and the resource type were not empty, and the create did not look the plan up, while the charge reads a rule
  only by an exact time unit, a catalog type and its plan. The MCP rule tools now name these answers, and the update's
  description says that it replaces the whole rule. `TestPricePlanRuleChecks*` (`internal/platform/admin`,
  `test/integration`) hold it. Not verified on a lab.
