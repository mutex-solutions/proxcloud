# Posting verified S3 requests and egress

**Default: preview only.** The [gateway ledger](managed-object-storage.md#request-and-egress-metering-preview) counts requests and HAProxy response bytes. It cannot measure body bytes, prove a complete month, or identify a historical payer by itself. No price is seeded and the ordinary billing jobs never consume this ledger. A site without independent, attributable evidence should stay on preview. Nothing here changes stored-size charges.

## 1. Authorize rates before the UTC month starts

Use this only on a site running **native** billing. On the protected operator host supply `S3_METER_POSTGRES_DSN` for the primary through the usual secret mechanism. `authorize` and `post` also require `PROXCLOUD_BILLING_PROVIDER=native` explicitly; do not override an external site's setting. No external rating or currency conversion is supported here.

In the portal, enable a **SCOPED** price plan with one service provider (the managed RustFS provider ID, no region restriction) and explicitly assign it to the paying profile. Plan activation and assignment must have recorded start dates no later than the first day of the usage month. Create one `s3_verified_period` rule, `month`, `ADD_TO_TOTAL`, with no filters/modifiers. Give all three attributes one open-ended tier starting at zero. Supply explicit zero rates for free dimensions. Each rate is in base currency, between 0 and 1,000,000 inclusive, with at most seven fractional places:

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

## 2. Seal a complete month with independent evidence

After the UTC month ends and every trusted source has drained, obtain independent evidence covering **every eligible event ID**, not just selected customers or a sample. One independent authority must verify request classification, the successful GET `%B` counter and actual GET body bytes delivered (including partial ranges); another must verify the bucket generation, project and billing profile **at the event time**. Both attest to the same complete provider-month. They must control separate signing keys; pin their raw Ed25519 public keys (hex) in `S3_METER_COUNTER_PUBLIC_KEY` and `S3_METER_OWNERSHIP_PUBLIC_KEY` outside the input. Never accept a key in the upload or give either signing key to the collector. Archive the source records and signed envelope independently.

The shipper and independent evidence producers are **not installed by ProxCloud**. An ordinary gateway archive or a set of client download lengths does not meet this contract. In particular a site that cannot correlate its independent observations to gateway event IDs cannot enable this billing path. Two signatures authenticate attestations; they cannot detect colluding authorities or prove that the independent archive actually covered a silent source.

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

Post after month-end **before the normal issuer finalizes that month**. The command verifies the sealed ledger snapshot again. It checks active billing, the current payer and enabled projects against the historical attestations, the authorized tariff against the current rule, and the exact UTC month of the payer's single open bill. It requires invoice currency to equal the site's base currency. Missing, ambiguous, closed, paid or wrong-month bills are refused. No bill is opened or issued; it never moves a late charge to the following month. Existing bill-wide adjustments are recomputed. The bill line and payer receipt commit in the same primary transaction under the normal billing-profile lock. An identical retry returns the original bill ID; a different plan cannot charge that payer-month again.

Sealing and posting briefly take a **table-wide shared lock** on the gateway ledger, blocking concurrent replay commits across providers while the month is checked. Schedule accordingly. If late events arrive before the first posting, reconciliation is required; after posting, retain the original bill and use the established manual correction process. The command does not amend an issued bill, cancel prior items or send payments. Back up tariff authorizations, seals and receipts together with usage and bills. Synthetic unit tests cover these gates and pricing calculations; no live gateway producer, end-to-end SQL posting or invoice delivery is certified here.
