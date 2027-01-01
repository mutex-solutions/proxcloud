## 2026-12-31: A payment settles only for the amount that was charged

**What changed:** The gateways report the amount and currency they took, and every settle path (the callback, the charge,
the scanner, a re-check) compares both with the transaction before it gives anything. A payment that differs stays `PENDING`
with `metadata.amountMismatch`, is not asked about again by the scanner, and waits for an operator. A saved-card charge settles
on the gateway's confirmation, without a second lookup when that names the amount and the currency. A
charge's money and its `SUCCESS` are one transaction under the profile's credit lock, and an answer that is older than a
hold neither settles nor ends the payment. Amounts of a request
pass one check of their size (`billing.CheckAmount`), deposits have a maximum, and the conversion to a gateway's unit
refuses what it cannot carry exactly.

**Why:** Settlement and amount checks were incomplete, and large amounts were not checked.

**Diagrams updated:** none; the containers and their relations are the same.
