### Fixed

- **Statement and invoice PDF lines add up to the total** (#1121, `internal/platform/billing/billpdf.go`,
  `internal/platform/billing/billpdf_test.go`, `docs/billing.md`). Open statements group short sandbox runs by project.
  For gaps over one cent, **Usage so far minus rounded items: statement only, never invoiced** appears before the
  subtotal on open statements. **Sub-cent difference after adjustments** can appear on statements and invoices.
  **Rounding** covers any remainder after tax. With $0.11 in printed items, $0.16 accrued and no tax or adjustments,
  the statement shows a $0.05 usage difference and no **Rounding** line.
