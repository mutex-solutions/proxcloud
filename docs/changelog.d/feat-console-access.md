### Added

- The console has the tabs **Access** and **Groups** under **Organization → Members** once the operator has switched on access
  grants. A manager gives a person or a group a level at a project, one server or the whole organization, with or without an
  end, changes and removes it, and keeps groups by hand or from the identity provider. The role `Basic`, which sees nothing
  until access is given, can be picked for an invitation, for a member and on the single sign-on page. A custom role named
  `BASIC` is now shown as `BASIC`. The single sign-on page also goes on showing a role that is saved there but can no longer
  be chosen. Somebody who manages the members of an organization and sees none of its projects finds both tabs through a link on
  the start page.
- `GET /organizations` and `GET /organizations/{id}` tell whoever manages the members of an organization that it has set up an
  identity provider: `ssoConfigured`.
