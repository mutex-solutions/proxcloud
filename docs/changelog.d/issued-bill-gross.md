### Fixed

- **Issued invoices round the adjusted net to cents before tax**, as collection does (#1153, refs #1129,
  `internal/platform/pricing/billagg.go`, `internal/platform/pricing/billagg_test.go`,
  `internal/platform/billing/billdto.go`, `internal/platform/billing/billpdf.go`,
  `internal/platform/billing/billpdf_test.go`,
  `test/integration/billdto_test.go`, `docs/api.md`, `docs/billing.md`). A fractional discount could leave the PDF
  and API total a cent above the payment. Open statements, stored amounts and charges are unchanged.
