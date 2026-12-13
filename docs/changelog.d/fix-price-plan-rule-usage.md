### Fixed

- **Price plans: a rule's Usage shows the open bills it charged and what it applied on them** (#917, refs #891,
  `internal/platform/admin/priceplan.go`, `internal/platform/admin/priceplan_repo.go`,
  `internal/platform/admin/priceadjustmentrule.go`, `internal/platform/admin/priceadjustmentrule_repo.go`,
  `internal/platform/mcp/tools_admin_pricing.go`, `web/admin/src/pages/system/PricePlanDetailPage.tsx`,
  `web/admin/src/docs/content/platform-admin/billing/price-plans.md`, `docs/api.md`). The **Usage** action on a pricing
  rule, `GET /api/v1/admin/price-plan/rule/{id}/usage` and the MCP tool `get_price_plan_rule_usage` answered 0 open
  bills and 0 applied for every rule: the route never read the bills. They now give the number of open bills the rule
  charged money on and the unrounded total it rated on them, before monthly caps, adjustments, discounts and tax, so the
  total can be higher than the bills' lines; `docs/api.md` has the exact definition. Both usage answers, the pricing
  rule's and the price adjustment rule's, now name the base currency the amounts are in (`currency`), and both dialogs
  show that currency's sign where they always showed `$`. The rule's dialog says under **Total applied** what the total
  is. Checked against PostgreSQL with a bill the charge job builds from the rule, another profile's open bill, a sent
  bill, other rules' charges, two free rules and a base currency of EUR
  (`test/integration/price_plan_rule_usage_test.go`, run by the CI job `go-test`), and in the console against its mock
  (`web/admin/e2e/price-plan-rule-usage.spec.ts`, which no CI job runs). Not verified on a lab.
