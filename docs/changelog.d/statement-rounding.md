### Fixed

- **Statement and invoice PDF lines add up to the total** (#1121, `internal/platform/billing/billpdf.go`,
  `internal/platform/billing/billpdf_test.go`, `docs/billing.md`). Open statements group short sandbox runs by project
  as invoices do. A rounding line shows any remaining difference between the printed amounts and the total.
