### Fixed

- **An invitation for another address says so before you confirm yours.** The invitation page asked a person with an
  unconfirmed address to confirm it, and only then said that another account is needed. Now it says so at once, shows the
  first letter and the domain of the invited address, and offers **Confirm email address** only when the invitation was
  sent to your address. In the API the `403` carries `errors.details.reason` `other_address`.
