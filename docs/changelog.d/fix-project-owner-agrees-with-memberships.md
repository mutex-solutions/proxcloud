### Fixed

- **The `owner` of a project answer is the project's `OWNER` member, not its creator** (#669, refs #660,
  `internal/platform/project/domain.go`, `internal/platform/project/handler.go`, `internal/platform/admin/user.go`).
  `owner` is the deprecated creator field: it is written once at create, and nothing that changes memberships updates it
  (a role change, removing a member from the project or from its organization, moving the project to another
  organization). `GET /project/{id}` and the other customer routes that answer a project therefore named an `owner` that
  was a plain `MEMBER`, or no longer in `memberships` at all, next to an `OWNER` membership of somebody else. A customer
  route that answers the project document (`/api/v1/project/...`; the list of projects carries no `owner`) now carries
  the first `OWNER` membership as `owner`. A project with no `OWNER` membership (a `MEMBER` can create one for selected
  members) answers the stored value while that user is still in `memberships`, and no `owner` key once they are not: an
  answer never names an `owner` who is not in `memberships`. The first `OWNER` membership, else the stored value, is the
  rule the operator side already used to find a project's owner (`GET /admin/user/project/{projectId}`); both now call
  the same function (`Project.OwnerSub`), and the operator side keeps a stored value that is not a member. The operator
  routes (`GET /admin/project/{id}`, the operator's project lists) answer the stored row, so their `owner` stays the
  creator. **For API clients the value of `owner` can change**: a project whose creator is not its first `OWNER` member
  answers that member, a project created by an operator, which stores no `owner` and answered none, now answers its
  `OWNER` member, and a project with no `OWNER` member whose creator left answers no `owner`. The stored field is not
  rewritten: it stays the creator. `TestAnswerProject_ownerFollowsMemberships` checks the answer (five of its seven
  cases fail when the answer carries the stored value, as on the previous `main`) and
  `TestProjectStoredOwnerStaysTheCreator` the stored document. Not verified on a lab.

### Changed

- **The billing guide says what a negative balance does to creates** (#669, refs #660, `docs/billing.md`, "Suspension
  lifecycle"; no product code). No create reads the balance: a create is refused by the project's status, and under an
  `ACTIVE` profile billing changes that status only through a suspension, whatever the payment mode. A `PREPAID` profile
  below zero keeps creating until the suspension policy suspends it, which is never while automatic suspension is off
  (the state an installation starts in). The section now says so, with the policy that stops a profile at zero and what
  it means for `POSTPAID` profiles.
