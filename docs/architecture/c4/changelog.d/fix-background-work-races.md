## 2026-12-26: a load balancer pair is looked at again after the start of its VM (no new element)

**What changed**
- `lbRetry`, the retries of a change that waits, also follow an apply that started the stopped VM of a tenant's pair or got no answer
  from one of its guests, and an apply of the certificate loop that started such a VM (`Handler.lbApplyAgain`).
  For a tenant's load balancer they end when it is `ACTIVE` with nothing waiting, or after six tries. A change that comes
  meanwhile and has to wait begins the six tries anew.

**Why**
- The pair read `DEGRADED` until the services sync after the one that had started the VM, long after the VM was back.

**Diagrams updated:** none; `c4-code.md`, the rows of `lbApplyPair` and `DeliverCertificates`.
