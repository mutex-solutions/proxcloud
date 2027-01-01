### Security

- **A project permission in a custom organization role counts only in the projects its holder is in,** on every route, also
  for project invitations. Any other project answers as one that does not exist, and a pending invitation whose sender cannot
  see the project is refused at accept. An `OWNER` or `ADMIN` of the organization, members who manage a project they are in
  and invitations of the operator console work as before. **After the upgrade**, if your organization has a custom role with
  `project:manage_members` or `project:*`, look at the members and the pending invitations of its projects and remove those
  you do not expect.
