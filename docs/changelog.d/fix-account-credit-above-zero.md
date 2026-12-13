### Upgrade notes

- **Three operator routes refuse an account credit amount they accepted with `200`** (#898, refs #890,
  `internal/platform/adminapi/accountcredits.go`, `internal/platform/admin/accountcredit.go`,
  `internal/platform/admin/accountcredit_repo.go`). The two grants refuse an amount of zero or below (`0`, `-0`, a
  negative amount) with `400 Invalid amount` and store nothing: `POST /admin-api/v1/account_credits` (and the MCP tool
  `create_account_credit`, which calls it) and the console's `POST /api/v1/admin/account-credit/{billingProfileId}`. On
  the Admin API a profile whose currency is not the base currency still gets its `501` before the amount is checked, as
  before. The console's grant also refuses a request without an amount, which stored a credit of 0. The console's
  update, `PUT /api/v1/admin/account-credit/{accountId}`, refuses an `amount` below zero with `400 Invalid amount` and
  leaves the credit as it was; an `amount` of `0`, what is left of a used-up credit, is accepted. An update without an
  `amount` is answered as before: it removes the stored amount, and the credit then counts as 0. The console's grant
  dialog already sent only amounts above zero, and the console does not send the update. Credits stored before the
  upgrade are not changed, and settlement still applies one below zero as a negative amount. They show in a billing
  profile's **Account credits** tab in the console and in `GET /admin-api/v1/account_credits?billing_profile_id=`, one
  profile at a time.

### Fixed

- **Account credits: the operator routes that grant a credit refuse zero and below, and the update refuses below zero**
  (#898, refs #890, `internal/platform/adminapi/accountcredits.go`, `internal/platform/admin/accountcredit.go`,
  `internal/platform/admin/accountcredit_repo.go`, `internal/platform/mcp/tools_admin.go`). These routes stored any
  amount that parsed. A negative credit lowered the profile's balance and, at settlement, was applied as a negative
  amount, so the bill was left with more unpaid than it was for; a granted credit of zero was a record with no use. Each
  route now answers as the upgrade note says before anything is written. An amount that is not a number keeps its `400`
  on each route, and a small positive amount (`0.0001`) is accepted as before: how many decimals a credit may have is
  not changed. The order of the currency check (`501`) against the amount check is not changed on either route. The MCP
  tool `create_account_credit` describes its `amount` as above zero. Checked through each router against PostgreSQL
  (`TestAdminAPIAccountCreditAmountAboveZero`, `TestAdminConsoleAccountCreditAmountAboveZero`,
  `TestAdminConsoleAccountCreditUpdateAmountNotBelowZero`, `test/integration/account_credit_amount_test.go`) with `0`,
  `-100`, `-0`, `0.0001` and a string on each grant, and `0`, `-100`, `-0.01`, `20` and no amount on an update of a
  credit of 50: after each request the profile's credit list and balance, or the stored amount, are read. The refused
  cases fail on the previous `main`. Not verified on a lab.
