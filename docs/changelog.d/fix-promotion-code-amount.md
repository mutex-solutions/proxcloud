### Fixed

- A promotion code made or changed by an operator gives the customer its amount. Before, redeeming it answered with
  success, but the credit was 0 and the organization's one redemption of the code was used up. Codes that already exist
  work without a change. A code without a valid amount is now refused with a message and does not use up the redemption
  (`internal/platform/promotion/handler.go`).
- The minimum deposit of a payment gateway is also enforced when it was saved as text through the API. Before, the
  customer saw the minimum but a smaller deposit was accepted (`internal/platform/billing/gateway.go`).

### Upgrade notes

- Credits of 0 from earlier redemptions are not repaired by themselves, and these customers cannot redeem the same code
  again. This read-only query on the portal database lists them, with the amount the code has today:

  ```sql
  SELECT c.id, c.doc->>'billingProfileId' AS billing_profile, c.doc->>'code' AS code,
         c.doc->>'createdAt' AS redeemed_at, p.doc->>'amount' AS code_amount
  FROM "promotionalCredit" c
  LEFT JOIN "promotionCode" p ON lower(p.doc->>'code') = lower(c.doc->>'code')
  WHERE c.doc->>'code' <> '' AND (c.doc->>'initialAmount')::numeric = 0
  ORDER BY redeemed_at;
  ```

  In the operator console, **Promotion codes → Promotional credits** shows the same for one billing profile: a credit
  with a code and the amount 0. For each one, use **Grant credit** on that billing profile with the amount of the
  code, then delete the credit of 0 so that the query no longer lists it. Leave the redemption record in place, or the
  customer can redeem the code a second time.
