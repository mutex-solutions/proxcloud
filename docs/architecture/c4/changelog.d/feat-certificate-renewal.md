## 2026-12-25: the portal gets certificates and renews them

**What changed**
- New component "Certificate renewal", `internal/platform/project/cloud_cert_issue.go` and `cloud_cert_alarms.go`, with the
  collections `certificateWatch` (one row) and `certificateAlarm`.
- `cmd/api` runs the certificate orders (`acme.Engine.Run`) and drains them at a stop. New maintenance job `certificates`
  (`RenewCertificates`, every minute), beside `certificatePlaces`, which delivers.
- New external system: a certificate authority with ACME, Let's Encrypt or one the operator names. None after an install.
- The Cloudflare DNS API is now also written to for the proofs of certificates, with a DNS token of the project.
- `certContent` is the one way to a certificate's content for a load balancer and for any other place.
- New calls `POST /project/{id}/certificates/check` and `POST .../certificates/{certId}/renew`; `acme` in the bodies of `POST` and
  `PUT .../certificates`.

**Why**
- What is asked for and what the content was ordered as are two fields of the row, so a lost request, a stop and an order for names
  nobody wants any more are all one comparison, and no state of "being converted" is needed for an upload.
- An apply pushes the certificate of the database when an appliance serves another one. With a restored database that is an older
  one, which may be revoked. A time in the database, written every minute, tells one that is more than an hour old without a
  switch that somebody has to remember, and the authority knows what was revoked.
- The hold sits where the content is opened, not in the loop: a listener that is saved is a second way to an appliance.
- Whether a certificate may go out and whether another may be ordered are two questions. The authority is asked about the content of
  now, whatever the row asks for next, and one it wants replaced at once stays held until its successor is there.
- What the rows say of the places comes from the same old database, so an observation holds the time the portal was last away, and an
  earlier one does not count.
- An order ends in the transaction that deletes its certificate or changes what that asks for. The engine's lock comes first there, as
  when it publishes (`certLocked`), and the lock of the project's certificates also covers the deletion of a DNS token they need.
- How a name is proved is one function (`certDoor`) and one writer (`CertificateDNS`), so that further ways need no change of the
  orders, the loop or the API.

**Diagrams updated:** c1-context.md (the authority), c2-containers.md (maintenance jobs), c3-components.md (rows "Certificate
orders" and "Certificate renewal"), c4-code.md
