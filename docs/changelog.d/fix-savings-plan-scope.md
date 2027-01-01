### Fixed

- A savings plan made for chosen customers (`accessMode: SCOPED`) was listed for and sold to every customer. Now only
  the billing profiles on the plan's list see it and can buy it. For everybody else it answers `404`, like a plan that
  does not exist. The customer's list no longer shows which billing profiles a plan is for. Existing contracts go on
  unchanged, and an operator can still give such a plan to any customer by hand.
- A `SCOPED` savings plan without a list of billing profiles is now offered to nobody. Before, it was offered to
  everybody. Every `SCOPED` plan made in the admin console is such a plan, because the console did not ask for billing
  profiles. Operators: **System → Savings plans** marks these plans "offered to nobody". Open each one, click **Change
  access**, and choose its billing profiles or make it `PUBLIC`.
- The admin console now asks for the billing profiles when you create a `SCOPED` savings plan, and can change who an
  existing plan is offered to.
- Pausing or forking a sandbox, or taking a snapshot of it, through the E2B API answered `503` at a location without
  snapshots, so clients tried again for nothing. It now answers `403`, as documented.
