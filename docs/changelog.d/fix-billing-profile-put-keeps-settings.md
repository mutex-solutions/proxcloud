### Upgrade notes

- **`PUT /admin-api/v1/billing_profiles/{id}` no longer resets what its body does not write** (#896, refs #890,
  `internal/platform/adminapi/billingprofiles.go`). A PUT no longer brings the payment mode, the tax and suspension
  settings or the activation record back to their defaults, no longer unlinks the profile from its organization when
  `organization_id` is left out, and no longer resets the invoice recipients to the body's email. The payment mode, tax
  payer flag, suspension override, tax configuration and invoice recipients are changed where they are set: the
  profile's page in the console (**Payment settings**, **Company and banking**, **Automatic suspension override**, **Tax
  configuration**, **Billing contacts**).

### Fixed

- **Admin API: a billing profile PUT changes only the contact and company fields** (#896, refs #890,
  `internal/platform/adminapi/billingprofiles.go`, `web/admin/src/docs/content/reference/billing-profiles.md`). The PUT
  replaced the whole stored profile with one built from its body. A PUT that carried only contact fields cleared the
  organization link, so the customer's reads of their profile answered 404, reset the payment mode to prepaid, the tax
  payer flag, the activation time and record, the suspension override and settings and the tax configuration set in the
  console, and replaced the invoice recipients with the body's email. It now writes the contact and company fields as a
  set (one the body leaves out is still cleared) and the member as before, `organization_id` and `currency` only when
  the body carries them, and leaves every other stored field as it is. `status` and `created_at` stay, and the answer
  has the same shape. `TestAdminAPIProfilePut*` run on PostgreSQL in the integration step of the CI job `go-test`; three
  of them guard behaviour that was already right. Not verified on a lab.
