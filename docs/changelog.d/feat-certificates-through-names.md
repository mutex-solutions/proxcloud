### Upgrade notes

- **A site that updates and does nothing sees no change.** Where the portal gets no certificates, nothing is asked and nothing is written.
  Where it does, a certificate that is proved with a DNS token goes on as before.
- **Leave TCP port 53 open** from the API to the resolvers it asks ([which](docs/configuration.md#certificates-the-portal-gets)) when
  customers are to use the CNAME record: without an answer these orders wait.
- **To let customers prove a domain at any DNS host**, set a site zone on the provider for zones at Cloudflare
  ([how](docs/cloud-integration.md#domains-at-cloudflare)). Choose an ending that you keep: customers make records that lead below it.

### Added

- **A certificate needs no DNS token any more where the portal can write anyway** ([the ways](docs/api.md)). For a domain that is a
  DNS zone of the project, here or at Cloudflare, and that uses the name servers of that zone, there is nothing to do. The customer's own
  TXT records at the name stay, also when he edits them during an order.
- **One CNAME record is enough for a domain at any other DNS host**, once, wildcards included. The form shows it ready to copy and looks
  whether it is right before the certificate is ordered. A record that leads to another project's place is not followed.
- **The names this cloud gives out are ready for certificates**: a project can get one for exactly the name of its own server or load
  balancer, and for no wildcard below it. No server gets such a name yet.
- When a way is closed before a renewal, for example because the zone was deleted or its token may not write any more, nothing is ordered. The
  row says why, and the certificate in use serves on. Only a token that lost the right minutes before still costs one failed try.
- Beside a domain that a DNS token proves, the form names the CNAME record that does it without the token.

### Changed

- **A project gets no certificate below the site's own ending with a token of its own**, also one that opens the whole domain at Cloudflare.
- A DNS token can be deleted when a CNAME record proves the domains it was needed for.
- A site zone cannot be given up in the minutes in which the proof of a certificate stands in it.
- When the site's own DNS server did not confirm the last change of a name where the portal has a record, nothing else is written at that name
  for five minutes at most, and an edit of it says until when. The change may still arrive, and would take back what was saved since.
