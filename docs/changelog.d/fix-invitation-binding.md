### Upgrade notes

- **Invitations: a project invitation the operator console sent in the 24 hours before the upgrade cannot be accepted**
  (#731). Such an invitation carries no mark of the operator, so its acceptance checks the right of the stored
  sender, which it never had: send it again from the operator console. A token of the operator realm on a customer
  route now answers `403` instead of making or reading a customer row.

### Security

- **Invitations bind to the proven address that accepts them** (#731, `internal/platform/user/user.go`,
  `internal/platform/org/invite.go`, `internal/platform/projectinvite/projectinvite.go`,
  `internal/platform/sso/service.go`). Organization and project invitations now follow one rule: the token finds the
  invitation, and only an account whose proven address is the invited one may see, accept or decline it. Both
  addresses are compared in one form, ASCII white space trimmed with ASCII letters in lower case and every other
  byte as it is: an organization invitation no longer folds Unicode case, so a look-alike such as the Kelvin sign for
  a `k` no longer reaches another person's invitation, and a project invitation to `Kate@Example.com` now reaches
  `kate@example.com`. An account with another address gets `403` with the invited address masked
  (`k***@example.com`), and an account looks up at most 30 invitation tokens a minute (`429`). A project invitation
  is checked again for its sender at accept (`project:manage_members`), and accepting it adds the organization and
  the project membership together or neither: a suspended project used to leave the person in the organization
  only. In an organization that requires SSO a project invitation to an address outside its verified domains needs
  `organization:manage_members`, when it is sent and when it is accepted. The accept records how the account signed
  in, in the audit event and on the new membership (`joined` in `GET /organizations/{id}/members`), with the sender (`invitedBy`) unless the
  operator console sent it. User rows are made
  only for tokens of the customer realm: a token of the operator realm made a second customer row with a proven
  address. `docs/auth.md` ("Invitation binding"), `docs/api.md` and the guide "Teammates and Invitations" say so.
  Checked by unit and integration tests; not run on a lab.
