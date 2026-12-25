### Upgrade notes

- **A site that updates and does nothing sees no change.** No authority is set after the update: nothing is ordered, no authority
  is asked, no mail is sent, and the *Certificates* page takes uploads alone, as before. The load balancers get no push from this.
- **To offer certificates that renew themselves**, set `api.certificates.letsencrypt: true` in the chart,
  `CERTIFICATES_LETSENCRYPT=true` in `.env` of Docker Compose, or `certificates.letsencrypt: true` in the installer's
  configuration. That accepts the subscriber agreement of Let's Encrypt. The API then needs to reach
  `acme-v02.api.letsencrypt.org` and `api.cloudflare.com` ([all of it](docs/configuration.md#certificates-the-portal-gets)).
- **From then on the owners of a project get mails about its certificates**, uploaded ones too: when one is about to end (30, 14, 7
  and 1 days before; at once for one that is that close already, never for one that has ended), and when a load balancer was not
  seen with the current one for a day, also one that somebody stopped on purpose. To switch them off, disable the template
  `certificate_alarm`.
- **After a restore of a copy that is more than an hour old, or when the portal was away for that long**, a load balancer that uses a certificate the portal got takes
  no change until the authority was asked about it, usually a minute or two, and until the new one is there when the authority wants
  it replaced at once, as a revoked one. Every such load balancer is then read once more, and pushed only where it serves another
  file. An uploaded certificate is not held.
- **Before a return to an older version**, know that it renews nothing: the certificates the portal got are served until they end.
  Upload your own in time.

### Added

- **The portal gets certificates from Let's Encrypt and renews them** (*Network, Certificates*), wildcards too, where the operator
  turned it on. A domain is proved by a DNS zone of the project, by a DNS token of Cloudflare, or, where the operator set a site
  zone, by one CNAME record at any DNS host. It works with the job scheduler off, and charges nothing. A certificate is renewed at
  one third of its lifetime before its end, or when the authority asks for it, always with a new key; every load balancer that uses it
  follows, and no listener is edited
  (`internal/platform/project/cloud_cert_issue.go`, [docs/api.md](docs/api.md)).
- **Let the portal renew** takes over an uploaded certificate under the same id. What is in service stays until the new
  certificate is there, and a try that fails changes nothing. **Replace**, with files of one's own, ends it again.
- **Alarms**, in the console and as one mail to each owner of the project: a certificate that is about to end, a renewal that has not come
  through for three days, a load balancer that does not take a new certificate for a day. The console says what became of the
  mail, also when the site has no mail server.
- `POST .../certificates/{certId}/renew`: a renewal now, or another try at once of an order that failed, three times in 7 days. Looking again at one that waits for a DNS token or a limit does not count.
- A test authority for trying it out (`PROXCLOUD_CERTIFICATES_TEST_DIRECTORY`), such as Let's Encrypt's staging. What it issues is marked
  as not publicly trusted, until one of a public authority has taken its place.

### Changed

- **A DNS token that a certificate is renewed with cannot be deleted** while no other token of the project reaches its domain.
  A token that Cloudflare refuses at a write is marked, and not used again until it is replaced or checked.
