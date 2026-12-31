### Fixed

- **Sign-up credits are given once for each organization.** Before, a second billing profile of the same organization got
  them again. An organization now has one billing profile of its own, and `POST /api/v1/billing-profile` answers `409` when
  there is one; a profile made there is now also the one the organization pays with. A profile or an organization that
  replaces a deleted one brings no new credits. An operator can still grant credit by hand.
- **Editing a payment transaction as an operator keeps its link to the credit it made**, so a refund still finds that credit
  and refuses one that is spent. An amount or an exchange rate that is no positive number, and an unknown status, are now
  refused; before, such a value was removed from the transaction without a message.
- **Editing other records as an operator**
  - A promotional credit takes no negative amount or validity, and an edit of one that does not exist writes no audit entry.
  - A promotion code with spaces around it is recognised as the duplicate of an existing one.
  - A user cannot get the email of another user, and a new email counts as confirmed only after the user's next sign-in.
  - A bill that is moved to another customer at the same moment is not paid, deleted or sent for the previous one: the
    operator gets a `409` and tries again.
- **Admin API, billing profiles:** `suspend` takes only an `ACTIVE` profile and `resume` only a `SUSPENDED` one, as in the
  console; any other status answers `400`. `PUT` answers `400` when `organization_id` names another organization than the
  profile has: set `billing_profile_id` of the organization instead.
- The refusal of a job replay is the same for everybody who is not an operator, whatever the job.
