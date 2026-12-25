# 10. One certificate store

## Status

Accepted. It holds for the certificates of projects. What stays outside of it is listed [below](#what-stays-outside).

## Context

A TLS certificate used to be part of the thing that serves it. A load balancer's listener had an uploaded file, a customer cluster's
Service named a Secret, the gateways of the platform had certificates of their own, and each of them had its own way to a new one. The
way for customers was by hand: upload another file, name it on each listener, delete the old one. A certificate that nobody replaced
ended.

Three things made that untenable:

- Let's Encrypt shortens the lifetime of its certificates, from 90 days to 45 in 2028. What has to be done by hand six times a year is forgotten
  once.
- One certificate is used in several places. "It was renewed" is true only when each of them was seen with the new one, and a key that
  leaked has to go from all of them before the old certificate can be declared invalid.
- A database of an older day can be restored. It knows an older certificate, which may have ended or been revoked since, and every part
  that brings a certificate somewhere has to know that.

Each of these could be solved in each place. Then there are as many renewals, retries, alarms and mistakes as there are places.

## Decision

**A project's certificates are in one table, `lb_certificates`, whoever made them and wherever they are used.** The table is the one the
uploads were in already, so nothing was migrated.

1. **The id stays, the content changes.** A place names the id. New content, by an upload, a renewal or a change from one to the other,
   is a new `generation` under the same id. No place is edited for it.
2. **The key is in this table alone**, sealed with the portal's encryption key and bound to project and id. One function hands the content
   out (`certContent`). Rules about what may go into service are there and nowhere else. Of what the portal got: nothing that has ended,
   nothing that is known to be revoked, and nothing while the database looks restored and the authority was not asked. An upload is the
   customer's own word, and none of this holds it back.
3. **One loop delivers.** It compares the content a certificate has with the one each place was last *seen* with, and asks the place again
   until the two are the same. A lost call, an appliance that was off and a stop of the portal are all this one case. "Current" is never
   said because something was sent.
4. **One loop renews.** What is asked for and what the content was ordered as are two fields of the row. Where they differ, or where the
   content is due, there is an order.
5. **An order is a row of its own, `certificateOrder`, and it outlives the certificate.** It is what the authority's limits are counted by.
   It keeps the public part of the certificate it made, and with that the receipt of a revocation (`revocation`).
6. **A revocation waits for what may still serve the old certificate, a day at most.** It asks the same facts as the delivery. No list of
   what a listener named earlier is kept: a load balancer that was not seen with its configuration of now counts as serving anything.

The portal's upkeep runs all of it, with the job scheduler off too, and nothing of it is charged.

### What stays outside

| Certificate | Why |
|---|---|
| The portal's own hosts | Traefik or the hosting cluster gets them. They have to renew while the API is down |
| The gateways of managed services on a site whose issuer is cert-manager | They renew by themselves today. A move would risk the entrance of the object storage and gain nothing |
| The operator's uploads for the platform's gateways | They belong to a platform installation, not to a project |
| A Secret in a customer's cluster that a Service names (`proxcloud.io/lb-tls-secret`) | The cluster makes it and holds its key. Its copy is a row of this table, with the cluster in place of the project, and follows the Secret |

## Consequences

- A new kind of place is one writer and one line where it is registered. It gets delivery, retries, alarms, the hold after a restore and the
  wait of a revocation without code of its own.
- A mistake in the loop meets every place. Therefore each place has a lock, a delivery reads the certificate after it has that lock, and the
  authority's limits are counted from receipts, not from what the loop remembers.
- The database and the encryption key together open every key and every DNS token of every project. A key service would hold them better, and
  would change one function.
- A certificate that is deleted, and a project that is deleted, leave their orders behind until 30 days after the end of the certificate.
  They hold domain names, public certificates and no key. The account at the authority stays as long as a revocation is not done.
- Who uploads a certificate revokes it at its issuer. The portal cannot: it has no account there, and says so.
- One name in the code is older than this decision: the table, its functions and some routes say "load balancer" (`lb`) for what is a
  certificate of the project.
