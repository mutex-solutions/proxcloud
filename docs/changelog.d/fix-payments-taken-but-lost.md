### Upgrade notes

- **Suspended customers who owe nothing are resumed by the first suspension pass after the upgrade.** This includes a
  customer whom an operator suspended on an earlier release while an overdue warning was open, or after an earlier suspension had been ended through the Admin API, because older records do
  not say who made the suspension. Suspend such a customer again if the suspension has another reason. Suspensions that an
  operator makes from this release on, in the console or through the Admin API, are not ended by the pass.
- **A suspension through the Admin API now follows the rule of the console.** When an overdue warning is open, a payment
  that clears the debt ends it. Before, such a customer stayed suspended until an operator resumed them.

### Fixed

- **A card payment is no longer lost when the customer closes the page or the API restarts during the charge.** The card
  was charged, but the bill stayed unpaid and blocked, or the deposit gave no credit. The charge now completes without the
  browser, and one cut short by a restart is settled by the regular payment check. The charge's id is on the payment at
  Stripe (metadata `reference`), so an operator can find it there. Charges made before this release do not carry it.
- **A customer who has paid does not stay suspended.** The check that ends a suspension ran once, after the payment mail,
  and was lost when it failed. It now runs before the mail, and every suspension pass repeats it.
- **A deposit made to pay a bill pays that bill, also when the request is interrupted.** The step is repeated until the
  bill is paid, for up to a day.
- **A bill that is being paid by bank transfer is not charged to the saved card as well.** Automatic charges wait up to
  10 days for the transfer. The console warns before a card payment for such a bill. A bill paid while the collect job
  runs is not charged either.
- **A bill below the payment provider's smallest charge no longer keeps a customer suspended when the charge was tried
  before the upgrade.** The older refusals are recognized now.
