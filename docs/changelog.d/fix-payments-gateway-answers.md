### Upgrade notes

- **Stripe with a restricted key:** give it write access to SetupIntents and read access to PaymentMethods and Refunds
  before the upgrade. Cards are now checked with a SetupIntent. A full secret key needs nothing.
- **Before you go back to v0.19.x:** wait until no refund is without an answer from the payment provider. The older
  version never asks about such a refund again, and refuses to refund the deposit a second time. This query on the
  portal's database must give no rows; the API asks again on its own while v0.20 runs:

  ```sql
  SELECT id, doc->>'externalId' AS payment, doc->'metadata'->'refund'->>'requestedAt' AS requested
  FROM "accountCreditTransaction"
  WHERE doc->>'status' = 'REFUNDED' AND doc->'metadata'->'refund'->>'status' = 'PENDING'
    AND coalesce(doc->'metadata'->'refund'->>'id', '') = '';
  ```

  If a row stays, look the payment up in the provider's console and refund it there.

### Fixed

- **Customers can add a card with Stripe in every currency.** The card check was a hold of 1.00 (100 in currencies without decimals), which is below Stripe's smallest charge in AED, CZK, DKK, HKD, HUF, MXN, MYR, NOK, PLN, RON, SEK, THB and VND, so no card could be added there. Stripe now checks the card without an amount.
- **A refund whose answer is lost no longer leaves the customer with both the money and the credit.** The credit is taken back before the payment provider is asked, a refund is made only once however often it is asked for, and one without an answer is asked about again until there is one. A deposit already refunded in the provider's own console can now be refunded here too, which takes the credit back.
- **A refund that fails late gives the credit back.** Refunds are checked daily for 35 days after they succeed, and a pending one for as long as it is pending. Before, a refund the bank returned weeks later cost the customer both the money and the credit.
- **A saved card is used to the end of its expiry month.** It was skipped from the first day of that month, when bills are collected. A card the bank has renewed at the provider is used again without the customer adding it.
- **A bill below the payment provider's smallest charge no longer tells the customer that the card failed.** It stays open, the card is not tried again every few days, and an overdue-bill suspension does not count it.
- "Last month" costs no longer show 0 on the last days of a month that follows a shorter one, such as 31 December.
