### Fixed

- **The CSV export of an audit log could hold a cell that a spreadsheet runs as a formula**, in the operator's export and in
  the organization's. A value that begins like a formula now has a single quote in front, so it opens as text. The JSON
  export is as before.
- **Your own security log did not show your API tokens.** Making or revoking a personal API token and changing custom
  info are there from now on. Earlier ones stay visible to operators only.
- **The operator's audit log says more exactly what was done.**
  - Adding or removing a member, changing a role and inviting people to a project are named so, no longer as the creation
    or deletion of a project or an organization. An invitation event names only the people who were really invited.
  - A password reset and the deletion of a credential name the user.
  - Deleting an image category names the image groups that went with it.
  - A re-check of a deposit or a charge that changes its status is recorded.
  - The address of the operator is the one the site's own proxy saw, or the peer's without a proxy.
- **An operator or an Admin API client who removed a member from an organization that requires single sign-on left that
  person's API and registry tokens in place.** They are deleted now, as when the organization removes the member. This
  concerns people the requirement covers. Others keep their tokens.
