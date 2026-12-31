### Fixed

- **A customer could end up with two savings contracts for one plan** when they were created at the same moment, and each
  discounted the bill. Now one is created and the others are refused, in the customer console and the operator console.
  Upgrade note: contracts that exist twice stay as they are. To find them, open **System → Savings plans → Contracts** in
  the operator console and look for a customer listed twice for one plan as ACTIVE or PENDING_PAYMENT, or run the query
  under "Savings plans" in `docs/billing.md`. The customer can cancel the one too many, unless it was paid upfront; an
  operator can remove it with `DELETE /api/v1/admin/savings-contracts/{id}`. Bills already issued do not change.
- **Changes a customer makes in billing were missing from the organization's audit log.** Creating, extending and
  cancelling a savings contract now writes an event with who did it and the old and new value. So do changes of the billing
  profile and of saved cards, a bill paid from credit, and a bank transfer reported or cancelled.
- **The limits on organizations per person and projects per organization did not hold** for creates that arrived at the
  same moment. They do now. An organization is no longer left without an owner when its creation fails halfway.
- **A bank transfer could be reported as made more than once**, which replaced the first report and mailed finance again, and
  a report could land on a transfer being cancelled. A second report now answers 409, and of a report and a cancel at the
  same moment only one happens.
