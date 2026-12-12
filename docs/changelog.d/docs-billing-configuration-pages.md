### Fixed

- **The operator's billing pages on tax, savings plans, invoicing and suspension say what the product does** (#913, refs
  #891, `web/admin/src/docs/content/platform-admin/billing/tax.md`, `savings-plans.md`, `invoicing.md`, `suspension.md`,
  `docs/billing.md`, `docs/quickstart.md`; text only). Tax: an all-countries rate applies only to customers whose
  country has no rate of its own, rates of the same country add up, a `SCOPED` rate taxes no one, "Applies to" is
  required, the window and further levels can be set only through the API and saving such a rate in the console removes
  them, and a deposit carries tax. Savings plans: below the commitment a no-upfront contract gives no discount and
  charges no minimum. Invoicing: the Invoice gateway and Mail gateway selections are stored and not used, every invoice
  is the built-in PDF, the seller block prints UEN and the GST number but not the VAT id, and "GST registered" decides
  the title and the tax lines. The PDF shows percentages rather than tax names and uses current seller details on
  download. A card charge can include tax even when the PDF shows the net amount. Suspension: a payment can lift a
  suspension under the platform policy only while that policy is on. An operator suspension without an open warning
  process requires Resume. There is no terminate action, a suspended profile is not billed for that time except a
  monthly price, and resellers are never suspended automatically. The two developer docs no longer describe the
  gateway selections as used.
