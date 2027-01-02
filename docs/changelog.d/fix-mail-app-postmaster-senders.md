### Fixed

- **Mail server**: removing the `postmaster` alias in Mailu no longer makes every later settings change, repair or update of the app fail. The health checks now take a clear refusal of this address as an answer. A deleted alias stays deleted. Update an installed app to version 1.0.1 to get the new checks.
- **Mail server**: the form refuses an entry in **Always accept mail from** that is neither a mail address nor a domain name, such as `@example.com`, and names it. Before, such an entry passed the form and made the installation or the change fail later. Enter `example.com` for every sender at that domain.
