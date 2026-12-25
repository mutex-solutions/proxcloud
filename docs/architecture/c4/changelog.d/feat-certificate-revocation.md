## 2026-12-25: certificates can be revoked

**What changed**
- New component "Certificate revocation", `internal/platform/project/cloud_cert_revoke.go`, with `internal/acme/revoke.go`. No new table: the
  receipt is `revocation` on the row of `certificateOrder`, and `revokeUpTo` and `revoked` are on the certificate.
- The maintenance job `certificates` asks the authority to revoke, before it looks at what is due.
- `POST .../certificates/{certId}/renew` takes `revokeOld`, `revokeNow` and `generation`.
- `certContent` gives out no certificate that is known to be revoked. After a restore, or a stop of more than an hour, `certRenew` also holds
  one that somebody asked to have revoked until its successor is there.
- `acmeAccount` of a deleted project goes when none of its receipts is open (`certDropAccounts`), no longer always with the project.
- ADR 0010 (`docs/adr/0010-one-certificate-store.md`) writes down the decision behind all of it: one certificate store.

**Why**
- The order's row has the certificate, which a revocation needs, and it stays when the certificate, its content or its project goes. A
  receipt anywhere else would have to be carried over each of these.
- The account that got a certificate signs the request to revoke it. Holding up the deletion of a project instead, until the authority
  answers, would need an end to the wait, and with that end the revocation would be lost.
- What still serves an old certificate is read from the hash each appliance runs, not from a list of old references: one more list is one
  more thing that can be wrong. A load balancer that is not settled counts as serving anything.
- Every certificate of before is revoked, not the last one alone. A place that is behind may have an older one, and a renewal that came a
  moment before the click would else leave the leaked one valid.
- The request names the generation it was made for, so one that comes twice orders and revokes no new certificate.
- What is revoked is a field of the certificate too, and not read from the orders each time: the content is opened at every apply.

**Diagrams updated:** c1-context.md (the authority), c3-components.md (rows "Certificate orders" and "Certificate revocation"), c4-code.md
