## 2026-12-31: Payments and suspensions finish without the request

**What changed:** A charge stores the gateway's payment id before the card is confirmed, and charges and deposit settles
run detached from the request. The transaction scanner also pays the open bill of a settled deposit. The suspension job
reviews the profiles it suspended on every pass; a suspension process records `suspendedBy` when an operator made it, in
the console or through the Admin API, and only the operator or a payment that settles ends such a one. The collect job waits
for a deposit that is being made for a bill.

**Why:** The steps after a payment ran once, on the request. A closed page, a restart or a failed write between them took
the money and left the bill unpaid or the customer suspended, with nothing to repeat the step.

**Diagrams updated:** none; the containers and their relations are the same.
