# Savings Plans

A savings plan is a committed-use discount. You pledge to spend a set amount each month on eligible resources, and in exchange, in a month whose matching usage reaches that amount, the committed amount is discounted by a percentage. Committing for longer — and paying more of it upfront — reaches a higher discount tier. The conceptual mechanics behind the discount are covered in [How Metering and Billing Work](/docs/concepts/billing-and-metering); this guide is the hands-on version.

Find them under **Billing → Savings plans**.

## How the discount is calculated

- Each plan your operator publishes covers a **resource scope** — the resource types whose usage it discounts, optionally narrowed by their attributes — and offers one or more **duration** choices (say 12 or 24 months).
- Inside a duration, the discount is **tiered by your monthly commitment**: pledge more per month and you unlock a higher percentage.
- Two tier schedules can sit side by side — **no upfront** (you just pay monthly) and **upfront** (you pay the whole commitment in advance for a deeper discount).
- A monthly bill whose matching usage reaches your commitment gets the committed amount discounted at your contract's rate; usage above the commitment is billed at the normal price. A month below the commitment gets no discount, and there is no minimum charge.
- Upfront payments are drawn down against your monthly bills, not charged a second time.

## Buying a plan

1. Open **Billing → Savings plans**.
2. Choose a plan from the catalog, which shows the plans offered to your billing profile, and read its discount schedule.
3. Select a **duration** (in months) from the dropdown.
4. Enter your **Monthly committed amount** in your billing currency. If the term lists a monthly maximum, you can commit up to and including that amount, whether or not you pay upfront.
5. Set the start: **This month** or **Next month**.
6. Optionally tick **Pay upfront** for the upfront tiers — bear in mind a paid upfront contract can't be cancelled.
7. Click **Purchase**. The contract shows up in your contracts table: **ACTIVE** without upfront payment, **PENDING_PAYMENT** with it.
8. For an upfront contract, open its menu and pay by card or bank transfer. For a transfer, the amount, the reference and the bank details then stand below your contracts, under the name of the plan. It costs the whole term's commitment less its discount, plus tax if your account is charged any, and it starts discounting once the money has arrived. If its start month has gone by then, the term starts in the current month, so you get every month you paid for. Until you pay you can still cancel it.

## Managing your contracts

The same page lists your contracts with their plan name, duration, monthly commitment, discount rate, and end date.

- **Extend contract** — pushes the end date out by the contract's own duration (a 12-month contract gains another 12 months). Upfront contracts can't be extended, since the extra months would not be paid for: buy a new one when the term ends.
- **Cancel contract** — offered for **non-upfront** active contracts, and for an upfront contract not paid yet. Cancelling stops the discount from applying going forward; a paid upfront contract always runs to its end date.

You can hold one contract per plan at a time, active or waiting for payment. Who bought, extended or cancelled a contract is in **Organization → Audit log**.

## What happens at expiry

A contract stops on its end date, and so does the discount — nothing renews on its own. To keep the savings, extend before it lapses or buy a new plan. It's worth a look near the end of a term: your usage may have grown enough to justify a bigger commitment, and a better tier, than when you first signed up.
