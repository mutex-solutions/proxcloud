### Upgrade notes

- **Approving a bank transfer whose pending deposit's amount is not above zero is refused** (#918, refs #890,
  `internal/platform/admin/banktransfer.go`, `internal/platform/payment/addfunds.go`). `POST
  /api/v1/admin/bank-transfer/{id}/approve` (and the MCP tool `approve_bank_transfer`, which calls it) answered `200`
  and made an account credit of that amount, or `500` when the deposit had no amount. It now answers `400 Amount is
  required and must be positive.` and writes nothing: the transfer and the deposit stay pending. Correct the amount with
  `PUT /api/v1/admin/account-credit-transactions/{id}`, sending the record's fields as stored with the amount changed (a
  field it is not sent is cleared), then approve again, or reject the transfer. Credits made before the upgrade are not
  changed, and settlement still applies one below zero as a negative amount.
- **A deposit or card charge whose stored amount is not above zero is not settled on any path** (#918, refs #890,
  `internal/platform/payment/addfunds.go`, `internal/platform/payment/collect.go`,
  `internal/platform/payment/scanner.go`). It stays `PENDING`: no credit, nothing paid on a bill. The deposit's
  re-check, `GET /api/v1/admin/account-credit-transactions/{id}/sync`, answers `400 Amount is required and must be
  positive.` where it answered `200`, or `500` with no amount. A card charge's re-check, `GET
  /api/v1/admin/collect-transactions/{id}/sync`, answers `200` with that message recorded on the charge, as the
  stuck-transaction scanner records it. Correct the amount with the record edit (for a charge, `PUT
  /api/v1/admin/collect-transactions/{id}`, sending the fields as stored), then re-check it.

### Fixed

- **A payment never becomes an account credit, or a bill payment, of an amount not above zero** (#918, refs #890,
  `internal/platform/admin/banktransfer.go`, `internal/platform/payment/addfunds.go`,
  `internal/platform/payment/collect.go`, `internal/platform/payment/scanner.go`,
  `internal/platform/mcp/tools_admin_billingops.go`, `docs/billing.md`). "Not above zero" is zero, below zero or
  missing. A settle took the transaction's stored amount as it was. The record edit of a pending deposit or charge
  accepts any amount and clears one it is not sent, and a customer's bank transfer request for an amount that rounds to
  zero at two decimals (`0.004`) is stored as `0`. So an approval or a settle could make a credit below zero, which
  lowered the profile's balance and raised the bill it settled, or record a payment of `0` or below on a bill the card
  had paid. A record with no amount crashed the settle: in the stuck-transaction scanner that ended the pass, so the
  other customers' payments and refunds after it were not settled, on that pass or the later ones. Every path that
  settles a payment now refuses such an amount (a bank transfer approval, a deposit's re-check, a card deposit, a card
  charge for a bill, an order or credit, the scanner), and the approval checks it before the transfer leaves pending.
  The scanner records the refusal as `Amount is required and must be positive.` with a warning logged, not as a gateway
  failure, and asks the gateway again on each pass until its 24 hour window ends. The record edit is unchanged: it edits
  deposits, charges and card registrations alike, and an edited amount is checked when the payment is settled. Refunds
  and the settlement of existing credits are unchanged. The MCP tool `approve_bank_transfer` names the refusal. Checked
  against PostgreSQL in `test/integration/deposit_amount_test.go`. Through the operator console's routes, a deposit
  edited to `-100`, `0`, `-0` or no amount is refused at approval with no credit, a zero balance and the deposit and the
  transfer pending, then approved once corrected to `10`, and a second approval gets its `409` as before; `0.0001` is
  approved as before (`TestBankTransferApproveDepositAmountAboveZero`). A customer's request for `0.004` is stored as
  `0` and its approval refused (`TestBankTransferApproveCustomerDepositRoundedToZero`). A deposit whose transfer is
  already `APPROVED`, edited to `-100`, `0` or no amount, is refused by its re-check, then settled by it once corrected
  (`TestDepositRecheckMakesNoCreditNotAboveZero`). A scanner pass goes on past a deposit with no amount and settles
  another customer's card deposit (`TestDepositScanGoesOnPastAmountNotAboveZero`). Card charges for a deposit, an order,
  a paid bill and an unpaid bill, stored with `0`, `-5` or no amount, stay `PENDING` with the message and the bill as it
  was, then settle once corrected and re-checked (`TestCardChargeAmountNotAboveZeroStaysPending`). The rule itself:
  `TestNewAccountCreditRefusesNotAboveZero`. The refused cases fail on the previous `main`. The card gateway is a
  stand-in. Not verified on a lab.
