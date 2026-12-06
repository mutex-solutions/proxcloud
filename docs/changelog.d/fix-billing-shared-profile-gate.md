### Upgrade notes

- **Billing: a billing profile that pays for a second organization answers only its own organization** (#739). The
  members of the second organization no longer read or change the profile (`404`): to give one of them its bills,
  add them to the organization that owns the profile. Where an operator moved the owner organization to another
  profile, its members reach the old profile again under their role: the read of it, its bills, transactions,
  payments and changes (`404` before); the organizations that pay with the old profile now get `404` on it.

### Security

- **Billing: one gate for a billing profile that pays for two organizations** (#739, refs #721,
  `internal/platform/org/service.go`, `internal/platform/org/billing_handler.go`, `internal/platform/org/policy.go`).
  Every route of a billing profile now asks the profile's own organization (its `organizationId`) and the caller's
  role there. The bill, transaction, payment and change routes took any organization an operator had set to pay
  with the profile, so an `OWNER` of that second organization could pay bills from, add cards to, change or delete
  the profile of another organization, while the credit, card, savings and bank-transfer reads asked the owner.
  The profile list, the read of one profile and the redeem of a promotion code follow the same rule. A member of
  the owner organization gets the answers of before while the owner pays with the profile; where an operator moved
  the owner to another profile, its members now reach the old profile's read, bills, transactions, payments and
  changes under their role, which answered them `404` before. A member of a second organization only gets `404`,
  as a stranger does (the credit, card, savings and bank-transfer reads answered a stranger `403`); a person in
  both gets the answers of their role in the owner. `docs/auth.md` says so. Checked by an integration test; not run
  on a lab.
