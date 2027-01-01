### Fixed

- A customer whose deposit or card was saved just before the API stopped, or while the database failed, no longer stays inactive. The payment scanner finishes the activation within about 20 minutes. It looks back 24 hours: activate a customer who was left waiting longer ago by hand.
- Payments that add up to the invoice total now close the bill. After a part was paid, tax on the rounded rest could ask for a cent more or less: 50 of 110 left 60.01. Bills that an earlier version left open by such a cent show 0 to pay, no longer count as overdue or as debt in the balance, and take no credit when they are paid from it.
- Recording a payment again after its answer was lost no longer books it twice. The operator console sends an `operationId` with each form; Admin API and MCP callers can send their own. The same id with another amount is refused with `409`.
- The dialog to pay with a new card shows what the card is charged, tax included, before you pay. It named only the amount before tax. The savings contract menu now says that its amount is before tax.
- A bill that shows 0 to pay, because less than half a unit of a currency without cents is left (0.30 JPY), no longer leads to warnings or a suspension for overdue bills. No card is charged for it either, and a customer without a card is not asked to add one for it.
- Refunded deposits stay in the customer's history and offer their credit note, as the refund email says. They used to disappear. While the payment provider has not confirmed the refund, there is no credit note yet (`409`).
- A credit note keeps the date on which the refund settled. The daily refund check used to move it to the day of the last check, and a refund that the provider sent a second time got a new date.
- In a currency without cents, a payment above the rest of a partly paid bill now credits exactly what was paid too much. For a bill of 100.50 JPY, 100 and then 2 gave a credit of 1 instead of 1.50.
- The receipt for a savings contract or an order no longer says that the amount was credited to the account balance.
- The bill page shows the tax and the rounding of the invoice PDF, also in currencies without cents. An untaxed bill in such a currency could show its rounding as tax. The bill API has a new field, `taxAmount`.
