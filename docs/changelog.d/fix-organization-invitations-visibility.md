### Security

- **Whoever invites people to an organization puts them only into projects they can see themselves.** A listed project that
  the sender cannot see answers as one that does not exist, and an invitation without a list means the projects the sender
  can see. At accept the sender's sight is asked again, also for invitations that are pending at the upgrade: a project they
  do not see is left out, and the others are joined. The default projects of an organization's single sign-on follow the
  same rule for a project that is added to them, and the `ADMIN` role, which opens every project, is granted only by an
  `OWNER` or `ADMIN`. For them nothing changes. **After the upgrade**, if your organization has a custom role with
  `organization:manage_members` or `organization:manage_roles`, look at the members of its projects, its admins and the
  default projects of its single sign-on, and remove what you do not expect. A pending invitation to the `ADMIN` role from
  the holder of a custom role is refused at accept: send it again as an owner or admin.
