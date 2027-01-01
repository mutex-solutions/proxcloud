### Fixed

- **A person who registers with a password can accept an invitation.** Their address counted as not confirmed, and the
  console had no way to confirm it. On a site whose sign-in service has a mail server, the invitation page and the start
  page now offer **Confirm email address**: the sign-in service sends the mail, and its link comes back to the
  invitation. On a site without mail the page still says to ask the operator. `GET /api/v1/account/details` answers
  `canConfirmEmail` when the button can work. The user page of the operator console shows whether the address is
  confirmed. Nothing has to be changed in Keycloak, and **Verify email** stays as it is
  ([what an operator needs](web/client/src/docs/content/self-hosting/sso.md#password-reset-mail)).
