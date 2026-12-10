### Fixed

- **The `owner` of a project answer is an `OWNER` member: the creator while they hold `OWNER`, else the first one**
  (#669, #740, refs #660, `internal/platform/project/domain.go`, `internal/platform/project/handler.go`,
  `internal/platform/admin/user.go`). `owner` is the deprecated creator field: it is written once at create, and
  nothing that changes memberships updates it (a role change, removing a member from the project or from its
  organization, moving the project to another organization). `GET /project/{id}` and the other customer routes that
  answer a project therefore named an `owner` that was a plain `MEMBER`, or no longer in `memberships` at all, next to
  an `OWNER` membership of somebody else. A customer route that answers the project document (`/api/v1/project/...`;
  the list of projects carries no `owner`) now carries the stored value while that user holds `OWNER`, and the first
  `OWNER` membership once they do not. A project with no `OWNER` membership (a `MEMBER` can create one for selected
  members) answers the stored value while that user is still in `memberships`, and no `owner` key once they are not:
  an answer never names an `owner` who is not in `memberships`. The operator side finds a project's owner
  (`GET /admin/user/project/{projectId}`) by the same rule: both call the same function (`Project.OwnerSub`), and the
  operator side keeps a stored value that is not a member. It used the first `OWNER` membership, else the stored
  value, so for a creator who holds `OWNER` after another `OWNER` member it now answers the creator. The operator routes
  (`GET /admin/project/{id}`, the operator's project lists) answer the stored row, so their `owner` stays the creator.
  **For API clients the value of `owner` can change**: a project whose creator does not hold `OWNER` answers its first
  `OWNER` member, a project created by an operator, which stores no `owner` and answered none, now answers its `OWNER`
  member, and a project with no `OWNER` member whose creator left answers no `owner`. The stored field is not
  rewritten: it stays the creator. `TestAnswerProject_ownerFollowsMemberships` checks the answer (four of its seven
  cases fail when the answer carries the stored value, as on v0.14.1, and the case of a creator who is the second
  `OWNER` fails when the first `OWNER` membership wins), `TestProjectOwnerSub` the operator side and
  `TestProjectStoredOwnerStaysTheCreator` the stored document. Not verified on a lab.
