### Fixed

- The project dashboard shows the billing profile’s outstanding amount before tax for open and issued bills. An
  unavailable amount shows as a dash (#1118).
  `web/client/src/pages/Dashboard.tsx`, `web/client/src/components/stat-card.tsx`, `web/client/src/lib/hooks.ts`,
  `web/client/src/lib/types.ts`, `web/client/src/mocks/fixtures/billing.ts`, `web/client/src/mocks/handlers/billing.ts`,
  `web/client/e2e/dashboard-billing.spec.ts`, `internal/platform/project/clientcloud.go`,
  `test/integration/project_cost_test.go`, `docs/api.md`, `docs/billing.md`.
