### Fixed

- A project that an operator moves to another organization now follows the rules of a customer's move: people who are not
  in the new organization lose their project membership and the credentials that act as them there, and only an owner or
  admin of the new organization stays an owner of the project. Before, every project role was kept.
  Adding somebody to a project in the operator console while the project moves answers `409`; try again.
- Removing somebody from an organization now deletes the organization's pending invitations of their address, and so does
  becoming a member another way. An invitation that is revoked while it is being accepted admits nobody.
  Declining an invitation that was replaced meanwhile leaves the new one.
- Inviting an address again replaces its pending invitation only for somebody who may revoke that one (`403`).
- A custom role can no longer be created with the name of a deleted role that members or pending invitations still have.
  The answer says so: give those members another role and revoke those invitations first. Existing roles are unchanged.
- An account can send 20 invitations a minute and 10 an hour to one address, for organizations and projects each, and make
  30 referral checks (`GET /affiliate/check`) a minute. Past that the answer is `429`.
  Inviting an address longer than 255 bytes answers `400`.
