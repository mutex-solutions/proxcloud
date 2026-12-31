### Fixed

- **Changes of a project's members were missing from the audit log.** Adding or removing a person or changing their
  project role now writes an event with who did it, the person and the old and new role. So do a project's move to another
  organization, its billing profile change, and the immediate deletion of a project and its cancellation.
- **Project invitations did not show in the organization's audit log.** Invitations sent, accepted, declined or revoked
  from now on are there. Earlier ones stay visible to operators only. An invitation an operator sent no longer names the
  invited person as its sender. Declining an organization invitation is logged as well.
- **Role changes in the audit log name the old and the new value**, for a member and for a custom role's permissions, also
  in the operator's log, which now says whose membership changed. Events of tokens and keys name the member they act for.
- **A removed person's tokens worked again when the person was added again.** Removing somebody from a project or an
  organization now ends their project tokens, sandbox keys and registry tokens there for good. Tokens left from an
  earlier removal end when the person is added again. Service accounts are not affected.
- **The test of a single sign-on address stored the address as typed in the organization's audit log**, which every member
  can read. It now stores the host name only. Upgrade note: events written before keep the address. If somebody tested one
  with a password or token in it, change that password or token at the identity provider.
