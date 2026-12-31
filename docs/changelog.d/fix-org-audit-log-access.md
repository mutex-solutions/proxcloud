### Upgrade notes

- **The organization's audit log is no longer open to every member.** Owners and admins of the organization read and export
  it as before, and a custom role does with the permission **View audit logs** (`organization:audit`). A plain member, and a
  custom role without that permission, gets `403` and no longer sees the page. Give the permission to the custom roles that
  need the log. The role `ADMIN` now holds it, so a custom role that is a copy of `ADMIN` also needs it to give somebody the
  role `ADMIN` or to give, change or take the project role `OWNER`.

### Fixed

- Removing a person who is not a member of the organization no longer writes that person's name and email address into the
  organization's audit log. The event holds only the id that was sent. Events from before the upgrade stay as they are.
- The permission **View audit logs** now decides who reads and exports the organization's audit log. Until now every member
  could, and a role with only this permission could not.
- When the login expired during a card payment or while a card was added, the console showed "This sign-in is not a customer
  account". The two confirmation routes now answer `401`, so the console renews the session and finishes the confirmation.
- The operator's audit log names the API key that was deleted, with its description. Events for a thing inside another one,
  for example a role or a member of an organization, now name both. The Admin API's member events name the member. Deleting
  an API key that does not exist no longer writes an event.
- Creating, rotating or deleting an additional S3 key of a project now writes the key's id and name into the audit event.
  Until now the event named only the project.
