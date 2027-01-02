# Certificates of a project

A project's TLS certificates are in one store ([ADR 0010](adr/0010-one-certificate-store.md)). This page says how one lives: where it
comes from, how it gets to the places that use it, and how it is replaced and revoked.

| For | See |
|---|---|
| What a customer sees and clicks | [Load balancers guide](../web/client/src/docs/content/guides/load-balancers.md) |
| How an operator turns on certificates from Let's Encrypt | [Configuration](configuration.md#certificates-the-portal-gets) |
| The routes | [API](api.md), "Certificates" |
| The tables | [Data model](data-model.md) (`lb_certificates`, `certificateOrder`, `certificatePlace`, `acmeAccount`) |
| The jobs | [Maintenance jobs](jobs-scheduling.md#maintenance-jobs) (`certificates`, `certificatePlaces`) and [durable jobs](durable-jobs.md) (`certificate.issue/v1`) |

## Its life

1. **Content.** A customer uploads a chain and a key, or the portal gets them from an ACME authority, where the operator offers one. An
   upload can be handed over to the portal later, and taken back. The id stays all the while. For an ACME DNS proof, use the CNAME the portal shows if available, or see [DNS providers](dns-providers.md) for credentials and checks.
2. **Places.** A project load balancer listener can name the certificate. A Kubernetes Service or Gateway on the project's public load balancer can also name it with `proxcloud.io/lb-certificate`. The key goes to the appliances, not to Kubernetes. See [Services](managed-k8s.md#tls-from-a-project-certificate) and [Gateways](managed-k8s-gateway-api.md#tls-on-the-platform-load-balancer).
3. **Delivery.** Each load balancer that names the certificate is given new content, the standby first, until both VMs were seen with it.
   The page says `CURRENT` only then. For a cluster, check Events on the Service if TLS does not come up. Before downgrading the portal or controller to a version without project certificate support, close the port or move TLS to a supported configuration and verify it. Older versions can pass traffic through without TLS.
4. **Renewal.** One third of the lifetime before the end, or earlier when the authority asks for it, always with a new key.
5. **The end.** A certificate in use cannot be deleted. The portal does not put an expired certificate it issued into new service. A running appliance can keep serving the files it already has; clients may reject them. An expired upload can still be served; the page marks it expired.

## Apps that use HTTPS

Each app role that uses TLS is a separate place on the certificate. For a name assigned by this cloud,
only the project that holds the app can prove the exact name, and only while the site holds its address record.

On renewal the portal sends the chain and key to the app's server and runs the app's `apply` script with
`APP_REASON=certificate`. Copying the files alone does not count: the place becomes `CURRENT` only after
the script succeeds with those files. If the server is off, start it. If the project is suspended or the
app is being changed, delivery waits. The portal checks again about once a minute and follows each role's
existing attempt rather than starting a second copy. If a script fails, the portal retries with the current
settings. Other roles can still renew their certificates.

## Choose or change a DNS proof

On **Certificates**, add the CNAME the portal shows when one is available. It needs no DNS credential. Otherwise use a connected zone or choose **Add token** under **DNS tokens**. [Cloudflare, DigitalOcean and deSEC](dns-providers.md) are offered for certificates. Only Cloudflare can connect zones for record editing. All three drivers have been tested against fake APIs only; check the result on your own domain.

The page shows the selected provider's fields, permissions and last successful write check. Saving a credential only proves that it sees the domain. Use **Prove writing** where offered, or [check the exact name through the API](api.md#dns-tokens-of-a-project). The portal writes and removes a test TXT value at the challenge name. The same API guide lists the exact fields and the read-only MCP discovery tools.

The portal chooses the proof again on renewal. A challenge is visible when at least one resolver answers and every answer contains the expected value. Cloudflare-only orders still wait up to 90 seconds after the last write. When a token from another provider covers the name, exactly one provider must match the public DNS delegation.

Existing Cloudflare credentials need no migration. During a mixed-version rollout, API clients can keep sending the legacy `token` field for Cloudflare; updated APIs also take `fields`. Wait for all API replicas to upgrade before adding DigitalOcean or deSEC credentials. Before rolling back, switch those certificates to another proof, finish TXT cleanup and remove the credentials. Older versions cannot read them, renew with them or clean up their TXT records.

To stop using a credential, set up and check another proof first, then replace the credential for any connected zone that needs it. The portal blocks deletion while a zone still depends on the credential or while a renewal has no other proof. A replacement deSEC token must pass a write check at the exact challenge name. Check for leftover test records before revoking the key at the DNS provider. A CNAME used for renewals must stay in place.

## Custom function domains

On an enabled public function edge, the portal orders and renews one DNS-01 certificate for each proved custom hostname. The certificate belongs to that binding: it is not listed under **Certificates** and cannot be borrowed, renewed, revoked or deleted there. It does count toward the 50 certificates a project may hold. Check the domain under **Functions**. A renewal retry does not replace a certificate that the store can still serve and that is still valid. Expiry and renewal alarms still apply, but the edge does not acknowledge certificate versions, so there is no delivery-lag alarm for these certificates.

The traffic CNAME proves ownership of the hostname to the portal. Set it exactly as shown, DNS-only, so the operator's public ownership resolvers can see it. It is separate from ACME's `_acme-challenge` record. Configure a [project DNS token or connected zone](dns-providers.md) with write access to the challenge. Without either, where the site offers a CNAME for certificates, the details of the function show the `_acme-challenge` CNAME to add while the order or a renewal waits (`CERT_DNS`, `CA_RETRY`), also on a site that hides **Certificates**; the order of the domain goes on by itself once the record is seen. Keep that CNAME in place for renewal. Check that the configured ownership resolvers and the authority can read the public zone. A timeout is not a negative answer; the edge can keep the previous positive proof for up to 15 minutes.

Use a publicly trusted default authority in production. For a test site, configure the [test ACME directory and its CA](configuration.md#certificates-the-portal-gets) and disable Let's Encrypt so that the test authority is the default. Clients visiting the custom domain must separately trust the test issuer. Remove the binding before removing its DNS credentials so the certificate service can finish cleaning up its challenge records.

## Revoke

A key that somebody else may have is of no use to him once the certificate is revoked and clients know it. `POST
.../certificates/{certId}/renew` with `revokeOld` or `revokeNow` does two things: it orders a new certificate with a new key, and it opens a
receipt for each certificate the portal got for this one before, as far as it has not ended. All of them, since nobody knows which key
leaked, and a place that is behind may have an older one.

**With `revokeOld` the revocation waits** for all of these, and the page lists what is missing:

- the new certificate is there;
- every place of the certificate is `CURRENT`. `PARTIAL`, `BEHIND`, `UPDATING` and `WAITING` do not count;
- every other load balancer of the project is settled: seen with the HAProxy configuration it is to serve now. One that is not may still
  serve a certificate its listeners named before (`mayServe`), also one that has nothing to do with this. What an appliance has of its
  UDP ports is not compared: they serve no certificate.

**After 24 hours it is revoked all the same**, whatever is missing, also the new certificate. A place that still serves the old one then
breaks for clients that check.

**`revokeNow` does not wait.** The console names the places before the click: while there is no new certificate, all that serve the one of
now. On a revocation that waits it ends the wait, and orders nothing.

**The authority is asked until it says yes.** The maintenance job `certificates` does it, again after 1, 2, 4 minutes
and so on, then every hour. "Already revoked" is a yes: the answer to an earlier try was lost. The receipt ends with the certificate at the latest, since
one that has ended needs no revocation. It gives the reason *key compromise*, which some browsers act on alone.

**Nothing loses a receipt.** It is on the order's row. New content, files of the customer's own, the deletion of the certificate and the
deletion of the project leave it. The project's account at the authority signs the request, and is deleted with the project only when no
receipt is open. While the maintenance jobs are off no authority is asked, and the receipts wait.

**In a suspended project** nobody can ask for a revocation. One that was asked for before goes on, and mostly takes its 24 hours: what
the places of such a project serve is not known.

**What the portal cannot revoke:** an upload, which its issuer revokes; and a certificate whose authority the site offers no more. Both are
refused with the reason. Ask before you replace a certificate with files of your own: the console offers the revocation for the certificate
in use only (the API takes the `generation` of one from before).

### Which revocations are open

The page shows the newest one of each certificate that a project has. One whose certificate or project was deleted is on no page. All of
them, in the portal's database:

```sql
SELECT doc->>'projectId' AS project, doc->>'certificateId' AS certificate, doc->>'authority' AS authority,
       doc->'revocation'->>'at' AS "at the latest", doc->'revocation'->>'message' AS "last answer"
FROM "certificateOrder" WHERE doc ? 'revocation' AND NOT doc->'revocation' ? 'endedAt';
```

Look there before you take an authority away, and before you go back to a version that knows no revocations.

## After a restore

A restored database can hold a certificate that was revoked after the copy was taken. This is about the ones the portal got; an upload is
brought to its listeners as before.

- The copy knows that it was revoked: the certificate goes into service nowhere, and the next one is ordered.
- The copy has the request and no word of its end, and is more than an hour old: the certificate goes nowhere before the next one is there,
  whatever the authority says of it. A stop of the portal of more than an hour while a revocation waits looks the same, and is treated so.
- The copy is from before it: when the copy is more than an hour old, nothing the portal got goes anywhere before its authority was asked. It
  wants a revoked one replaced at once, and what is in service stays until the new one is there
  ([more](jobs-scheduling.md#maintenance-jobs)).
- That needs the authority to answer. When it cannot be reached, the certificate of the copy goes out after that one try, unless the
  copy knows that it was revoked, or that somebody asked for it. An authority that has no renewal windows never says it: ask for a renewal by hand there.
- A receipt that is open in the copy and was done since is asked for once more. The answer is "already revoked".

## In the log and the audit trail

- Audit: `REVOKE` by the person who asked, and `REVOKE` by the system when the receipt ended, with the fingerprint of the old certificate. The
  second one has the outcome `FAILURE` when the certificate ended before the authority could be asked.
- Log: `certificate revocation: tried again later`, with the certificate, the authority and its HTTP status.
