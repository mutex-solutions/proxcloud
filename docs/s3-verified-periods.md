# Posting verified S3 requests and egress

**Default: preview only.** The [gateway ledger](managed-object-storage.md#request-and-egress-metering-preview) counts requests and HAProxy response bytes. It cannot measure body bytes, prove a complete month, or identify a historical payer by itself. No price is seeded and the ordinary billing jobs never consume this ledger. A site without independent, attributable evidence should stay on preview. Nothing here changes stored-size charges.

## 1. Authorize rates before the UTC month starts

Use this only on a site running **native** billing. `s3-meter` is in the `proxcloud-api` image of the installed version: [Run s3-meter](managed-object-storage.md#run-s3-meter) shows how to start it and where `S3_METER_POSTGRES_DSN` comes from. `authorize` and `post` also require `PROXCLOUD_BILLING_PROVIDER=native` explicitly. In the API's container it is the installation's own setting; with `docker run` pass it with `-e PROXCLOUD_BILLING_PROVIDER=native`, only for a site that runs native billing. Do not override an external site's setting. No external rating or currency conversion is supported here.

Use the existing Admin API with an authenticated principal authorized to manage price plans and update the paying profile. Send the following bodies as `application/json`. The plan activation and assignment timestamps are recorded by the server; finish all three requests before the usage month starts.

1. **`POST /api/v1/admin/price-plan`** — set `SITE` to the managed RustFS external service ID. Use the returned plan `id` as `PLAN`.

   ```json
   {"name":"Verified S3 usage","enabled":true,"accessMode":"SCOPED","serviceProviders":[{"serviceId":"SITE"}]}
   ```

2. **`POST /api/v1/admin/price-plan/rule`** — add the one monthly rule to `PLAN`. The values below are examples, not default prices. Omit `to` for an open-ended tier and set free dimensions explicitly to zero. Each rate is in base currency, between 0 and 1,000,000 inclusive, with at most seven fractional places.

   ```json
   {
     "name":"Verified S3 requests and egress",
     "pricePlanId":"PLAN",
     "resourceType":"s3_verified_period",
     "timeUnit":"month",
     "applyMethod":"ADD_TO_TOTAL",
     "prices":[
       {"attributeName":"requests_a","tiers":[{"from":0,"value":0.000005}]},
       {"attributeName":"requests_b","tiers":[{"from":0,"value":0.0000004}]},
       {"attributeName":"payload_egress_gb","tiers":[{"from":0,"value":0.01}]}
     ]
   }
   ```

3. **`PUT /api/v1/admin/billing-profile/PROFILE`** — assign the plan to the active payer. First read `GET /api/v1/admin/billing-profile/PROFILE`. `pricePlanIds` replaces the entire list: append `PLAN` to any existing IDs and preserve the effective public-price setting (`true` if the old list was empty, otherwise preserve `includePublicPricePlans`). Example for a payer previously using only public plans:

   ```json
   {"pricePlanConfig":{"pricePlanIds":["PLAN"],"includePublicPricePlans":true}}
   ```

The payer must have a currency and must not have another applicable S3 period rule. Do not change unrelated rates or assignments to force authorization through.

| Attribute | Unit billed once per bucket generation per period |
|---|---|
| `requests_a` | One verified eligible class A request |
| `requests_b` | One verified eligible class B request |
| `payload_egress_gb` | 1,000,000,000 independently measured successful GET response-body bytes; not `%B`, TLS wire bytes, object size or requested range length |

Before first-of-month midnight UTC, authorize **this payer, provider, plan and month** (example month):

```sh
s3-meter authorize -provider SITE -month 2027-01 -payer PROFILE -plan PLAN
```

The primary records the exact rule fingerprint and currency once. There is no backdating or overwrite. A competing applicable monthly S3 rule, public or global-only plan, changed rule or currency cannot silently substitute a new price. If a contract changes, leave the affected month unposted and authorize the next month separately. Authorization neither creates nor sends a bill.

### Capture funding before the month starts

For the reference ownership export, the ownership authority must also run this **before midnight UTC**, after attaching the provider to each funded project. Use a private directory, the primary DSN and explicit native billing as above. Keep the file immutable outside the portal database.

```sh
umask 077
mkdir -m 700 /private/owners/2027-01
s3-meter capture-owners -provider SITE -month 2027-01 -out /private/owners/2027-01/open.json
```

The database clock determines which snapshot is possible. Before the month, `capture-owners` records each attached project's effective payer (direct profile first, otherwise the organization's) and funding revisions. During the month it refuses. After the month it can produce only a closing snapshot, never replace missing opening evidence. Keep the same native billing configuration, run the version that records funding moves on **every** writer throughout the interval, and retain bucket creation and deletion history. If retention or move tracking lapses, do not sign.

### The invoice waits

From the authorization on, the payer's invoice **of that month** is not issued until its period is posted (section 3) or you record that nothing is charged for it. The daily issuer and every other issuer call check it, log `invoice not issued: its S3 period is neither posted nor recorded as no charge` with the billing profile, month and provider, and try again on the next run. Nothing else waits: not the payer's other months, not other payers. An issued invoice is never opened again and a charge is never moved to another month. Setting the status of that open bill to `SENT` or `PAID` by hand (`PUT /api/v1/admin/bill/{id}`) is refused with `409` for the same reason, and so is a change of its billing profile, or a move of another bill of that month to this payer. Once the period is posted, its bill can be issued but not moved to another billing profile. Other edits of the bill are not refused.

```sh
s3-meter settlements -provider SITE
```

It lists every authorized payer and month with the sealed evidence, whether the payer has usage in it, the approval, the reason for no charge or the bill, and `holdsInvoice`.

When nothing is to be charged, because the sealed month has no usage of this payer, the evidence never came, or you waive it, record it with the reason:

```sh
s3-meter no-charge -provider SITE -month 2027-01 -payer PROFILE -reason "gateway logs of 12 January lost"
```

The next issuer run sends the invoice without an S3 charge. The record is final: the period can no longer be posted, and a posted period cannot be recorded as no charge. It works on stored records only, so also after the provider is gone.

## 2. Seal a complete month with independent evidence

After the UTC month ends and every trusted source has drained, obtain independent evidence covering **every eligible event ID**, not just selected customers or a sample. One independent authority must verify request classification, the successful GET `%B` counter and actual GET body bytes delivered (including partial ranges); another must verify the bucket generation, project and billing profile **at the event time**. Both attest to the same complete provider-month. They must control separate signing keys; pin their raw Ed25519 public keys (hex) in `S3_METER_COUNTER_PUBLIC_KEY` and `S3_METER_OWNERSHIP_PUBLIC_KEY` outside the input. `seal` reads both from its environment: set them on the API (`api.extraEnv` of the chart, or `environment` of the service `api` in a Compose override), or pass them with `-e` to `docker run`. Never accept a key in the upload or give either signing key to the collector. Archive the source records and signed envelope independently.

The site operates the shipper and the observers. The reference exporters below do not install or qualify an observer. The [gateway spool publisher](managed-object-storage.md#continuous-collection-from-a-trusted-spool) archives the same gateway records that feed the ledger. That archive, a second copy of it, or a set of client download lengths does not meet this contract. In particular a site that cannot correlate its independent observations to gateway event IDs cannot enable this billing path. Two signatures authenticate attestations; they cannot detect colluding authorities or prove that the independent archive actually covered a silent source.

### Prepare a draft from two site archives

Gateway chart source 0.5.4 adds an optional correlation header. On a platform **whose BOM actually ships that chart or newer**, set `spec.objectStore.meterEventHeader: true` via the installation API and apply. It is off by default. On the tenant listener, HAProxy removes any upstream `X-ProxCloud-S3-Event-Id`, then sets its own transaction UUID on admitted bucket-scoped, non-OPTIONS 2xx responses. An internal backend retry retains the transaction ID; another client request gets another ID. The admin listeners are unchanged. The ID is observable to the caller and is **not** authentication. Accept it only as seen by the qualified observer directly on the authenticated tenant gateway response, never from customer reports or from caches replaying a header. This change neither publishes nor pins the chart.

**Qualify the site first.** Before relying on a complete period, independently demonstrate coverage of both replicas and replacements, all client paths, and clock alignment with request start (not response completion). Use known empty and nonempty objects, bodyless methods, range GETs, lists, multipart operations, retries, interrupted deliveries, and requests spanning midnight UTC. Verify independently counted GET body bytes and the applicable HAProxy GET response-counter semantics separately. A body accepted by a backend socket, `Content-Length`, requested range size, TLS wire length, or a second copy of the original access log is not proof. Check that headers are absent outside the eligible tenant path and no observer receives signed URLs, keys, credentials, or object contents in its archive. If an operation, cached response, delivery failure or missing source cannot be accounted for, stay on preview. No such site qualification has been run by this change.

#### Export counters from a site HTTP observer

`export-counters` is an offline adapter for **one site-controlled HTTP/1.1 observer** with two independently recorded journals. Use one logical source covering all paths and replicas, not a separate invocation per pod. The site operates and qualifies the observer; the command does not intercept traffic. At the observer:

- In the exchange journal, record each eligible request's gateway UUID, UTC start second, bucket, method, scope, final status and measured HTTP response counter. Classify the request directly from the observed method and path, then discard the target. A bucket GET, PUT or POST counts as A; object GET, DELETE and HEAD count as B. Measure `responseBytes` at the gateway's HTTP accounting boundary with a separate transaction tap qualified against `%B`, **not** a copy of the access log or the TLS socket byte count.
- In the delivery journal, count actual downstream GET body bytes, excluding headers, trailers and transfer framing. For example, at a qualified receiver sum the byte counts returned by body reads, including the last read even when it also returns an error. Record `finished` or `interrupted` with the actual total, **including an explicit zero** for a measured empty body. Do not infer bytes from the request range, declared length or response counter. A new client attempt gets a new ID. If delivery cannot be measured, leave the journal undrained.
- Allocate contiguous `seq` values at the source starting at 1 per journal, provider and request-start month. Persist them across restarts. Only after accounting for **all** starts in `[from, until)`, including runs finishing in the next month, append the next numbered record with that exact UTC month's watermark. A GET-free delivery journal still needs its watermark. Never renumber surviving rows or reconstruct watermarks from file length. Keep only the fields below, never URLs, request headers, object keys, payloads or credentials.

Example `requests.ndjson` for a single range GET:

```json
{"provider":"SITE","source":"edge","seq":1,"entry":{"eventId":"01234567-1234-4000-8000-123456789012","startedAt":"2027-01-31T23:59:59Z","bucket":"sample-bucket","method":"GET","scope":"object","status":206,"responseBytes":519}}
{"provider":"SITE","source":"edge","seq":2,"watermark":{"from":"2027-01-01T00:00:00Z","until":"2027-02-01T00:00:00Z"}}
```

Matching `deliveries.ndjson`:

```json
{"provider":"SITE","source":"edge","seq":1,"entry":{"eventId":"01234567-1234-4000-8000-123456789012","startedAt":"2027-01-31T23:59:59Z","outcome":"finished","bodyBytes":410}}
{"provider":"SITE","source":"edge","seq":2,"watermark":{"from":"2027-01-01T00:00:00Z","until":"2027-02-01T00:00:00Z"}}
```

```sh
s3-meter export-counters -provider SITE -month 2027-01 -source edge \
  -requests /private/counters/requests.ndjson -deliveries /private/counters/deliveries.ndjson \
  -out /private/counters/january.ndjson
```

The exporter matches deliveries by event ID and start second, not finish order. Missing or duplicate observations, impossible counts, a different source, sequence gaps or missing watermarks fail without publishing a file. The report identifies the source and month, counts measured and interrupted GETs, and separates class counts, GET response bytes and GET payload bytes. Only GETs contribute to either byte total. The journals have the same private file and size limits as the archives below, plus one terminal record each within the size limit.

#### Export event-time ownership

After month-end, the ownership authority captures the closing inventory on the primary, then joins the two retained snapshots with event IDs, request seconds and bucket names from the counter archive **offline**:

```sh
s3-meter capture-owners -provider SITE -month 2027-01 -out /private/owners/2027-01/close.json
s3-meter export-owners -provider SITE -month 2027-01 \
  -before /private/owners/2027-01/open.json -after /private/owners/2027-01/close.json \
  -counters /private/counters/january.ndjson -out /private/owners/january.ndjson
```

The closing snapshot reads live and archived RustFS bucket generations and funding together, not the S3 usage ledger. Each snapshot is a private JSON file limited to 32 MiB, 50,000 projects and 50,000 generations. A reused name resolves only if a single generation covers the **whole** request second. Missing or overlapping history, a project absent from either funding snapshot, or a changed funding source, payer or move revision blocks the export. This includes a move away and back between captures even without intervening usage. An organization payer change does not affect a directly funded project. This path cannot split charges or establish funding for a project added after the opening capture. Keep the originals for independent review; neither export certifies coverage.

#### Join the archives

The `draft` command is an offline **publisher**, not either measurement authority. It joins two independent, immutable, sanitized NDJSON files supplied by the site. Each contains only eligible events for one provider and closed UTC month. Example counter row (separate measured integer strings):

```json
{"provider":"SITE","eventId":"01234567-1234-4000-8000-123456789012","startedAt":"2027-01-31T23:59:59Z","bucket":"sample-bucket","method":"GET","scope":"object","status":206,"gatewayGETBytes":"519","payloadGETBytes":"410"}
```

Matching row from the **independent historical ownership** archive. Do not infer a past payer from today's inventory:

```json
{"provider":"SITE","eventId":"01234567-1234-4000-8000-123456789012","startedAt":"2027-01-31T23:59:59Z","bucket":"sample-bucket","bucketResourceId":"GENERATION","projectId":"PROJECT","billingProfileId":"PROFILE"}
```

Use private regular input files (`0400` or `0600`), under operator-controlled parents, with one newline-terminated event per row. `startedAt` must be an exact second in the half-open request-start month; both byte fields are zero for non-GET. Scope is `bucket` or `object`. No raw URL, object key, IP, header dump or body is accepted. Both archives are bounded: 32 MiB, 50,000 rows, 4 KiB per row each. Split neither a period nor the two sources into artificial subperiods to bypass a bound. Keep all input and output under the site's approved private evidence retention policy.

```sh
umask 077
mkdir -m 700 /private/operator/s3-review-2027-01
docker run --rm --network none --user "$(id -u):$(id -g)" \
  --mount type=bind,source=/private/counters/january.ndjson,target=/in/counters.ndjson,readonly \
  --mount type=bind,source=/private/owners/january.ndjson,target=/in/owners.ndjson,readonly \
  --mount type=bind,source=/private/operator/s3-review-2027-01,target=/out \
  --entrypoint s3-meter "$PROXCLOUD_API_IMAGE" draft -provider SITE -month 2027-01 \
  -counters /in/counters.ndjson -owners /in/owners.ndjson -out /out/draft.json
```

It needs no database and no network. Run it as the account that owns the two private files and the new directory.

The join refuses duplicate or missing events, identity/time/ownership conflicts, malformed rows and partial final lines. It computes each archive SHA-256 over its exact bytes and writes a new private file atomically; an existing output is never replaced. An interrupted invocation can leave a private `.s3-draft-*` file: check whether the intended output exists and validate it before retrying or disposing of any file. Only the count and `complete:false` are printed. An identical retry on the same immutable inputs to a **new** name yields the same content. Retain the original two archives, reviewed material and signatures for disputes; remove discarded drafts and abandoned temporaries only after confirming they are no longer needed. The publisher deletes no source archive.

**Every draft has `complete:false`.** Even two matching archives can be missing the same traffic. There is no override, signature generation, DB access, seal, rate authorization or posting step in `draft`. The independent authorities must separately verify full coverage, measured bytes, ownership and archive digests before issuing a *new* jointly attested `complete:true` envelope as below. If they cannot establish completeness, do not change the flag or sign. Empty archives cannot produce a draft. The site must operate its observer, retain ownership snapshots and manage both signing keys.

### Submit an independently reviewed envelope

**Before signing**, compare the unsigned `complete:false` draft with the raw eligible-event ledger for the same provider and closed request-start UTC month. `reconcile` compares totals: one extra request can cancel one missing request. `check-draft` compares event IDs instead. It reads the existing ledger in one SELECT, installs no schema, and does not take the seal's writer-blocking lock.

```sh
s3-meter check-draft -provider SITE -month 2027-01 < /private/operator/s3-review-2027-01/draft.json
```

`ledgerOnly` counts observed events absent from the draft; `draftOnly` counts draft events absent from the ledger. `conflicting` counts shared IDs with different request seconds, bucket generations, projects, classes or response-byte counts, including ledger rows without an attributed owner. Each ID counts once. The report prints at most ten example UUIDs with reason codes, not customer details. A discrepancy prints the report and exits nonzero. Check source archives for missing, delayed or replayed segments; never manufacture rows to make the report pass. Duplicate IDs or out-of-month timestamps in the draft are input errors, not usage to add together.

`ledgerFieldsMatch: true` describes only that snapshot. The ledger can cross-check GET response bytes and reject an impossible payload count, **not** verify delivered payload bytes, historical payer, or whether both sources missed the same traffic. This command neither changes the draft nor signs, seals, posts or reserves a period. Late arrivals can change a subsequent comparison; the signed seal still performs its own locked verification.

Supply a single JSON envelope: `evidence` is an object; `countersSignature` and `ownershipSignature` are standard base64 signatures. Example **inner value only**, with placeholder digests:

```json
{"version":1,"provider":"SITE","month":"2027-01","complete":true,"counterArchiveSHA256":"<64 lowercase hex>","ownershipArchiveSHA256":"<distinct 64 lowercase hex>","events":[{"eventId":"01234567-1234-4000-8000-123456789012","startedAt":"2027-01-31T23:59:59Z","bucket":"sample-bucket","bucketResourceId":"GENERATION","projectId":"PROJECT","billingProfileId":"PROFILE","requestClass":"B","gatewayGETBytes":"519","payloadGETBytes":"410"}]}
```

Let `H` be lowercase hexadecimal SHA-256 of the **exact bytes of the inner JSON value** (from its `{` through its `}`, including internal whitespace). Counters signs the ASCII string `proxcloud:s3-period:v1:counters:` followed by `H`; ownership signs `proxcloud:s3-period:v1:ownership:` followed by `H`. Do not pretty-print or re-encode the inner value after signing. Both byte fields are explicit nonnegative decimal integer **strings**, both zero for non-GET. An empty month requires `events: []`. Never substitute `%B` for an unknown body length.

```sh
s3-meter seal -provider SITE < signed-month.json
```

The seal refuses an open month, more than 50,000 eligible events, envelopes over 32 MiB, bad signatures, missing/extra/duplicate events, non-unique ownership, or mismatched records. It freezes requests A/B and payload bytes by bucket generation, project and payer. A generation with more than one historical payer in the period is refused, not guessed. `evidenceSHA256` in the output identifies the normalized projection input, **not** the signature message. Replaying the same seal is safe; competing evidence cannot overwrite it. Save the output and compare its exact lines with both archives before posting. Sealing never writes a bill.

## 3. Post to an existing open bill

```sh
s3-meter post -provider SITE -month 2027-01 -payer PROFILE -plan PLAN -seal EXACT_EVIDENCE_SHA256
```

Post after month-end; the [invoice waits](#the-invoice-waits) for it. The command verifies the sealed ledger snapshot again. It checks active billing, the current payer and enabled projects against the historical attestations, the authorized tariff against the current rule, and the exact UTC month of the payer's single open bill. It requires invoice currency to equal the site's base currency. Missing, ambiguous, closed, paid or wrong-month bills are refused. No bill is opened or issued; it never moves a late charge to the following month. Existing bill-wide adjustments are recomputed. The bill line and payer receipt commit in the same primary transaction under the normal billing-profile lock. An identical retry returns the original bill ID; a different plan cannot charge that payer-month again.

### Approve and let the portal post

Instead of `post` you can approve the exact sealed evidence for a payer on the authorized plan, and let the portal's scheduler post it:

```sh
s3-meter approve -provider SITE -month 2027-01 -payer PROFILE -plan PLAN -seal EXACT_EVIDENCE_SHA256
```

This is off by default. Turn it on with `PROXCLOUD_S3_PERIOD_POSTING_ENABLED=true` in the API's environment (`api.extraEnv` of the chart, [`portal_values`](install.md#more-portal-settings) with the installer, `S3_PERIOD_POSTING_ENABLED=true` in `.env` on Compose); it needs native billing and the scheduler. Every hour at :10 the job `s3PeriodPosting` posts the approved periods with the same checks and the same receipt as `post`, so a period is charged once. It never signs, seals or approves, and a period that is only sealed is not touched. A period it cannot post, for example because an event arrived after the seal, is logged as `approved S3 periods not posted` with the cause and tried again; its invoice keeps waiting. Settle it with `post` once the cause is gone, or with `no-charge`.

Sealing and posting briefly take a **table-wide shared lock** on the gateway ledger, blocking concurrent replay commits across providers while the month is checked. Schedule accordingly. If late events arrive before the first posting, reconciliation is required; after posting, retain the original bill and use the established manual correction process. The command does not amend an issued bill, cancel prior items or send payments. Back up tariff authorizations, seals and receipts together with usage and bills. Tests with synthetic evidence cover these gates, the pricing, the posting and the held invoice on PostgreSQL; no live gateway producer is certified here.
