### Upgrade notes

- **`POST /admin-api/v1/billing_profiles` stores the platform base currency when the body carries no `currency`** (#909,
  refs #890, `internal/platform/adminapi/billingprofiles.go`). The answer and the stored profile carry it where they
  were blank; a `currency` of only spaces counts as none, and with no base currency configured it stays blank. A
  `currency` that is sent is stored as sent. A profile created before this release keeps a blank currency, and a credit
  in the base currency to it still answers `501 NOT_IMPLEMENTED`. To give it one: while it is `NEW`, activate it (`POST
  /admin-api/v1/billing_profiles/{id}/activate`), which sets the base currency; in any status, send a PUT that carries
  `currency` (a PUT also replaces the contact and company fields and needs the member, so send them as stored), or enter
  the currency in the **Currency** field of the profile's **Address** tab in the operator console and save. An `ACTIVE`
  profile with a blank currency is also given the base currency when the charge job next reads it.

### Fixed

- **Admin API: a refused or failed billing profile create writes nothing, and a profile created without `currency` takes
  a credit** (#909, refs #890, `internal/platform/adminapi/billingprofiles.go`,
  `web/admin/src/docs/content/reference/billing-profiles.md`). Without `organization_id` the create made the profile's
  organization before it checked the members, so a create refused for `members: []` (`400`) or for a member `sub` no
  user has (`404`) left an empty organization that the Admin API cannot delete. The members are now checked before
  anything is written, and a create that fails after making the organization leaves nothing either. A profile created
  without `currency` was stored with a blank one, so a credit in the base currency to it answered `501 NOT_IMPLEMENTED`
  until it was activated; it now takes the credit at once, as the upgrade note says. A create that fails in the
  database, and a create or PUT whose read of the member fails, answer `400 The billing profile could not be saved. Send
  the request again.` without the database's message (the failed read of the member answered `404 User not found`).
  `TestAdminAPIProfileCreate*` (`test/integration`) run on PostgreSQL in the integration step of the CI job `go-test`; 6
  of their 15 cases guard behaviour that was already right. Not verified on a lab.
