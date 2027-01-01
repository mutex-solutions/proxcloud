### Fixed

- **Workload identity: a stranger can no longer use up the exchange limit of your rule.** The limit of 30 token requests a
  minute for one rule counted requests without a valid token too, from any address, and the audience of a rule is often
  public. Now it counts per rule and address. The limit of 60 a minute for one address stays.
- **PowerDNS: the API key goes only to the address that you entered.** ProxCloud followed a redirect of the PowerDNS API and
  sent the key along. A change could also look saved although the redirect had dropped it. Redirects are no longer followed.
  If your `apiUrl` works only through a redirect, for example from `http` to `https`, zones and records stop working after
  the upgrade until you enter the final address. **Test connection** says so.
  The final address can also be saved for a provider with managed reverse zones, if it serves the same zones and PTR records.
- **Network connections: a repeated request no longer holds up other network changes.** Asking again for a pair that already
  has a request or a connection, or asking or accepting past a limit, is answered at once. Before, it took the lock that
  all network changes share and checked the location first, so other customers could get `Another network change is being
  applied`.
