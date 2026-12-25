### Upgrade notes

- **A site that updates and does nothing sees no change.** The update requests no revocation: that takes somebody who presses **Revoke** on a
  certificate that the portal got. Those are renewed by themselves as before. Uploaded certificates and their load balancers are not touched.
- **Before a return to an older version**, let the open revocations end: the older portal does not know them, and asks no authority. The
  page *Certificates* does not show all of them, since a revocation outlives its certificate and its project.
  [One query lists them](docs/certificates.md#which-revocations-are-open).

### Added

- **A certificate whose key leaked can be revoked** (*Network, Certificates*, **Revoke**), when the portal got it from an authority. *Renew
  and revoke* gets a new one with a new key, waits until it was seen on every load balancer, and then has the authority declare the old one
  invalid; after 24 hours that happens whatever still serves it. *Revoke now* does not wait, and names the load balancers that break
  before the click ([docs/certificates.md](docs/certificates.md#revoke)).
- The page lists what a revocation still waits for. That can be a load balancer that does not use the certificate: one that has not
  taken its last change may still serve what its listeners named before.
- An authority that does not answer is asked again until it does. Deleting the certificate or the project loses no revocation.
- `revokeOld`, `revokeNow` and `generation` in `POST .../certificates/{certId}/renew`; `revoked`, `revocation` and `mayServe` in the answers
  ([docs/api.md](docs/api.md)).
- [ADR 0010](docs/adr/0010-one-certificate-store.md), one certificate store, and [docs/certificates.md](docs/certificates.md), how a
  certificate lives from its order to its end.

### Changed

- **A certificate that is known to be revoked goes into service nowhere any more**, as one that has ended, also after a restore of the
  database. A load balancer whose listener names it keeps what it serves and takes no change until the new one is there.
- The page says of an uploaded certificate that the portal cannot revoke it: ask the authority that issued it, and replace it.
- The account of a deleted project at an authority stays until a revocation it signs is done.
