### Fixed

- **A payment settles only for the amount that was charged.** A deposit or card charge now gives credit, or pays a bill, an
  order or a savings contract, only when the amount and the currency the payment provider took are those of the
  transaction. If they differ or are missing, nothing is settled: the transaction stays pending with the reason for an operator, and the
  log has `alert=payment_amount_mismatch`. What to do then is in `docs/billing.md`.
- **Large amounts are checked.** A deposit is at most 1,000,000,000 in the currency of the billing profile. Bills, orders and
  savings contracts keep their own price. An amount that cannot be sent to the payment provider exactly is refused, and an
  amount in a request can have at most 34 digits, for customers and operators. A saved-card deposit above the provider's own
  maximum is answered with `400` and the reason.
- **Prices and deposit limits that cannot be read are refused when they are saved.** This applies to the prices, filters and
  modifiers of a price plan rule, the service providers of a price plan, the minimum deposit of a payment gateway and the
  minimum deposit of the automatic activation. A minimum deposit of a gateway that is stored already and cannot be read
  counts as none.

### Upgrade notes

- A card charge of a bill that is stored without a currency is not settled by the scanner any more once the currency is
  corrected: use Re-check after the correction.
- Payments that are open during the upgrade settle as before, as long as the provider took the amount they were made for.
