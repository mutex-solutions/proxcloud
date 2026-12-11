### Upgrade notes

- **Approving a bank transfer whose pending deposit's amount is not above zero is refused** (refs #890,
  `internal/platform/admin/banktransfer.go`, `internal/platform/payment/addfunds.go`).
  `POST /api/v1/admin/bank-transfer/{id}/approve` (and the MCP tool `approve_bank_transfer`, which calls it) answered
  `200` and made an account credit of that amount, or `500` when the deposit had no amount. It now answers
  `400 Amount is required and must be positive.` and writes nothing: the transfer and the deposit stay pending. Correct
  the amount with `PUT /api/v1/admin/account-credit-transactions/{id}`, sending the record's fields as stored with the
  amount changed (a field it is not sent is cleared), then approve again, or reject the transfer. Credits made before
  the upgrade are not changed, and settlement still applies one below zero as a negative amount.

### Fixed

- **A bank transfer approval never makes an account credit of an amount not above zero** (refs #890,
  `internal/platform/admin/banktransfer.go`, `internal/platform/payment/addfunds.go`,
  `internal/platform/mcp/tools_admin_billingops.go`, `docs/billing.md`). "Not above zero" is zero, below zero or
  missing. The approval made the credit from the deposit's stored amount as it was. The record edit of a pending
  deposit accepts any amount and clears one it is not sent, and a customer's bank transfer request for an amount that
  rounds to zero at two decimals (`0.004`) is stored as `0`. So a credit below zero could lower the profile's balance
  and raise the bill it settled. The approval now checks the amount before the transfer leaves pending. The record
  edit is unchanged: it edits deposits, charges and card registrations alike, and an edited amount is checked at
  approval. Refunds and the settlement of existing credits are unchanged. The MCP tool `approve_bank_transfer` names
  the refusal.
  Checked through the operator console's routes against PostgreSQL in `test/integration/deposit_amount_test.go`: a
  deposit edited to `-100`, `0`, `-0` or no amount is refused with no credit, a zero balance and the deposit and the
  transfer pending, then approved once corrected to `10`, and a second approval gets its `409` as before; `0.0001` is
  approved as before (`TestBankTransferApproveDepositAmountAboveZero`). A customer's request for `0.004` is stored as
  `0` and its approval refused (`TestBankTransferApproveCustomerDepositRoundedToZero`). The refused cases fail on the
  previous `main`. Not verified on a lab.
