# ProxCloud — Data Model (PostgreSQL / JSONB)

ProxCloud persists everything in a single PostgreSQL database, reached through
`internal/pgdoc` — a thin document store over JSONB. Each former document
"collection" is now its own **table with exactly two columns**:

```sql
create table "<name>" (id text primary key, doc jsonb not null)
```

The table names are the old collection names verbatim (they carry camelCase, so
SQL always double-quotes them: `"organization_members"`, `"cloudResource"`). The
whole document lives in the `doc` jsonb column; the primary key lives in the
separate `id` text column. There are about 70 such document tables spanning
identity/tenancy, billing, payments, pricing, the cloud resource cache, and
platform configuration. This document is the schema reference: the core
entity-relationship diagram, per-table field notes for the major tables, and a
reference table for the long-tail.

The stored JSON is produced from the Go structs via their `json:` tags
(`encoding/json`). Fields below are taken from those structs and, where a table
stores a free-form document with no dedicated struct, from the keys the code
actually reads and writes (marked **runtime doc, schema inferred from usage**).
See [architecture.md](architecture.md) for how these tables are wired into
services and jobs.

---

## Data conventions

These hold across the schema; individual tables note only their departures.

- **Primary ids are 24-char hex strings, held in the `id` column.** They are
  generated app-side by `pgdoc.NewID()`: 4 time bytes (unix seconds,
  big-endian) + 5 per-process random bytes + 3 counter bytes, hex-encoded.
  Because they are time-prefixed and counter-tailed, lexicographic id order ≈
  insertion order — which keyset (marker) paging and recency sorts rely on. Ids
  are plain 24-char hex strings end to end — there is no separate binary id type
  and no id-vs-hex-string dual keying. Structs declare
  `ID string \`json:"id,omitempty"\``, but the id is **not** stored inside `doc`
  — it lives in the `id` column and is injected back (as both `id` and `_id`,
  for struct and free-form readers) on read. A filter
  on `_id`/`id` (or `{"_id": {"$in": …}}`) is rewritten to address the `id` column
  directly; cross-table references (`organizationId`, `billingProfileId`,
  `projectId`, `serviceId`, …) store that same hex string inside `doc`.
- **A few tables key on a meaningful string id** instead of a generated one:
  `adminPermission.id` is the e-mail address or account ID an operator role was given to,
  `hmac_keys.id` is the `pk…` access-key id, `shedLock.id` is the lock name,
  `cloudDownload.id` is the **hash** of the download token, and some `pricePlan`
  ids are config slugs.
- **Internal ids vs. external cloud ids.** `externalId` holds the backing
  system's id (Proxmox VMID for servers and templates, the volume `volid`, the
  vnet name, the firewall group name; the RGW bucket name), *not* a ProxCloud id.
  Everything else (`projectId`, `userId`, `serviceId`, …) is an internal id.
  A project's Proxmox binding carries its PVE `pool`.
- **Foreign keys are application-level.** The tables carry no `references`
  constraints — every table is just `(id text primary key, doc jsonb)`, so
  Postgres enforces no referential integrity. The "FK" relationships below are
  id references the services join in code: a few via hand-written `LEFT JOIN` on
  `doc->>'…'`, most via a second lookup by id.
- **Embedded vs. referenced is a per-aggregate choice.** Project memberships and
  attached cloud services are **embedded** as JSON arrays inside the `project`
  document's `doc`, and a `bill`'s line items + applied credits are **embedded**
  inside the bill. Organization membership, by contrast, is a **separate**
  `organization_members` table. Expect this asymmetry.
- **Money is `decimal.Decimal`, stored as a JSON string (`"12.34"`).**
  `shopspring/decimal` (de)serializes as a decimal string, which Postgres keeps
  at full precision in `jsonb` and never as a float. Monetary fields are often a
  pointer (so "unset" is distinguishable from "zero"). Filters that compare money
  cast `(doc->>'f')::numeric`.
- **Timestamps are stored as RFC3339 strings (`"2026-07-06T09:14:56.44Z"`).**
  `time.Time` / `*time.Time` serialize via `encoding/json`; `omitempty` omits nil
  pointers. Most tables carry `createdAt` / `updatedAt`; some stamp `createdAt`
  immutably on insert (e.g. `cloudResource`). Range filters cast
  `(doc->>'f')::timestamptz`; expression indexes use the IMMUTABLE `pgdoc_ts()`
  wrapper (a bare `::timestamptz` cast is not immutable, so cannot be indexed).
- **null-vs-absent is preserved via `omitempty`** — the "drop null fields"
  parity rule still holds. A partial update that clears a field emits a jsonb
  key-removal (`-` for a top-level key, `#-` for a dotted path) — the `$unset`
  equivalent — so the key is *removed*, not set to JSON `null`. A `{f: nil}`
  filter matches "absent or JSON null".
- **NON_NULL serialization.** DTOs omit null fields but keep non-null *empty*
  collections (`memberships:[]`, `customInfo:{}`), so the wire shape is stable.
- **Secrets.** `externalService.secret` (Proxmox API token secret, RGW keys, kubeconfigs) is
  encrypted at rest and decrypted in memory on read; `hmac_keys.secretKey` is
  encrypted the same way, since SigV4 needs it back; `cloudDownload` stores only the hash of its token (the raw token
  is returned once and never persisted).
- **Indexes are Postgres expression indexes** over the jsonb, created
  idempotently at startup by each repo's `EnsureIndexes` (via
  `Store.EnsureIndex` → `create index if not exists … on "<table>"
  ((doc->>'field')…)`). API replicas take the same transaction-scoped advisory lock per table
  when creating its indexes at startup. `IF NOT EXISTS` alone can race with a replica whose
  index is not yet committed. A unique index still fails if existing rows contain duplicate keys.
  Hot query paths are backed this way — e.g.
  `(doc->>'sub')` unique on `users`, `(doc->>'organizationId')` on
  `organization_members`, and compound expression indexes like
  `(organizationId, sub)`. Uniqueness is enforced by **unique** expression
  indexes; a duplicate raises SQLSTATE 23505, which `pgdoc.IsDup` detects (the
  get-or-create races branch on it). A missing table auto-creates on first write.
- **Indexes of tables that can hold millions of rows** are built by `DB.BuildIndexes` instead, after the API answers:
  one after the other with `create index concurrently`, so reads and writes go on, also those of a replica on the
  previous release. One replica builds (an advisory lock that the others only try for); a build that broke off leaves an
  invalid index, which the next try drops and builds again. Another index that has the name of one of these, on another
  table or with other columns, is left alone and named in the log until you rename or drop it; the other indexes are
  still built. A failure is logged and tried again after 1, 2, 4 minutes and so on, every hour at most, and never stops
  the API. The lists are next to the queries:

  | Index | Serves |
  |---|---|
  | `auditEvent_organizationId_id` on `(organizationId, id, timestamp)` | an organization's audit log, its searches and exports |
  | `auditEvent_actorId_id` on `(actor.id, id, timestamp)` | an account's audit log |
  | `auditEvent_projectId_id` on `(projectId, id, timestamp)` | the operator's audit log of one project |
  | `bill_billingProfileId` on `(billingProfileId)` | the open and the issued bill at each charge, bill lists and counts |
  | `cloudResourceHistory_projectId_serviceId` on `(projectId, serviceId)` | the archived resources that a charge still owes an interval for |
  | `cloudResourceHistory_cloudResourceId` on `(cloudResourceId)` | the archive of one resource |
  | `cloudResourceHistory_billingProfileId` on `(data.billingProfileId, serviceId, type)` | the runner minutes of a billing profile |
  | `durable_job_created` on the columns `(created_at DESC, id DESC)` | the newest jobs on the operator's job page |

  `cloudResource` is small enough for `EnsureIndex`: `projectId`, `(serviceId, externalId)` and `userId`. So is
  `pvePublicIp`: `(projectId, serviceId)`. A query uses an
  expression index only when it writes the expression the same way, so build filters with the store's operators.
- **Atomicity via transactions (pgx).** The old single-document
  `FindOneAndUpdate` / optimistic-concurrency patterns are replaced by
  `DB.WithTx` + row locks: `GetForUpdate` / `FindOneForUpdate` issue
  `SELECT … FOR UPDATE`, and every `Store` call made with the transaction's ctx
  runs on that transaction. The cloud-cache upsert/OCC runs inside `WithTx`, and
  so does the charge, under an advisory lock on the billing profile
  (`pgdoc.LockXact`).

### Filter operator subset

Repos query with the same `M{"field": value}` / `M{"field": {"$op": value}}`
shape as before; `pgdoc.translateFilter` renders it to a SQL boolean over
`(id, doc)`. The supported operators are `$eq` (implicit), `$ne`, `$in`, `$nin`,
`$exists`, `$gt`, `$gte`, `$lt`, `$lte`, `$or`, `$and`, `$regex`, and
`$contains` / `$elemMatch`. Dotted paths address nested objects
(`doc#>>'{a,b}'`), and `_id` addresses the `id` column. Array-of-object
membership uses jsonb `@>` containment (`$contains` / `$elemMatch`) — an
explicit opt-in, since scalar equality does not implicitly match array
elements. Anything outside this subset is hand-written SQL: the **three former
aggregation pipelines** are now plain queries — a `GROUP BY doc->>'type'` (and a
`(type, serviceId)` group for the adjusted counts) for the cloud per-type
resource counts, and a `LEFT JOIN "billingProfile" b ON b.id =
c.doc->>'billingProfileId'` for the savings-contract ↔ billing-profile lookup.
The distributed job lock is likewise raw SQL (see `shedLock`, below).

### Seeded config vs. runtime tables

| Kind | Tables |
|---|---|
| **Seeded / operator-configured** (define how the platform behaves) | `platformConfiguration`, `billingConfiguration`, `pricePlan`, `pricePlanRule`, `priceAdjustmentRule`, `taxRate`, `savingsPlan`, `flavor`, `flavorCategory`, `imageGroup`, `imageCategory`, `instanceMetadataOption`, `messageTemplate` (system templates seeded at startup), `thirdPartyIntegration`, `customMenuItem`, `promotionCode`, `adminRole`, `roleDefinition`, `adminPermission`, `externalService` |
| **Runtime** (produced by customer + system activity) | `users`, `organization`, `organization_members`, `access_grants`, `access_groups`, `access_group_members`, `access_signins`, `project`, `billingProfile`, `bill`, `accountCredit`, `accountCreditTransaction`, `collectTransaction`, `creditCard`, `creditCardTransaction`, `bankTransfer`, `promotionalCredit`, `promotionCodeRedemption`, `savingsContract`, `suspension`, `identityValidation`, `projectInvite`, `order`, `affiliateEntry`, `reminderNotification`, `builtInInvoice`, `cloudResource`, `cloudResourceHistory`, `cloudDownload`, `usageMetrics`, `pvePublicIp`, `networkPeering`, `auditEvent`, `externalResourceProvider`, `hmac_keys`, `shedLock` |

---

## Core ERD

The core is the tenancy spine (user → organization → project), the billing hub
(`billingProfile` and everything that hangs off it), the pricing catalog, and the
cloud cache. Long-tail tables are in the [reference table](#reference-table-long-tail-tables).

Every box below is one jsonb document table, keyed by the `id` column (shown as
`PK`). The edges are **application-level id references** the services resolve in
code — there are no database foreign keys. `PK`/`FK`/`UK` here describe intent,
not enforced constraints (the one exception is `_id` uniqueness, which is the
`id` primary key, and the handful of `UK` fields backed by unique expression
indexes).

```mermaid
erDiagram
    users ||--o{ organization_members : "sub"
    organization ||--o{ organization_members : "members"
    organization ||--o{ project : "owns"
    organization }o--|| billingProfile : "billingProfileId"
    project }o--o| billingProfile : "billingProfileId"

    billingProfile ||--o{ bill : "billingProfileId"
    billingProfile ||--o{ accountCredit : "billingProfileId"
    billingProfile ||--o{ accountCreditTransaction : "billingProfileId"
    billingProfile ||--o{ collectTransaction : "billingProfileId"
    billingProfile ||--o{ creditCard : "billingProfileId"
    billingProfile ||--o{ promotionalCredit : "billingProfileId"
    billingProfile ||--o{ suspension : "billingProfileId"
    billingProfile ||--o{ savingsContract : "billingProfileId"
    billingProfile |o--o| identityValidation : "identityValidationId"

    bill ||--o{ collectTransaction : "billId"
    creditCard ||--o{ collectTransaction : "creditCardId"

    pricePlan ||--o{ pricePlanRule : "pricePlanId"
    pricePlan ||--o{ priceAdjustmentRule : "pricePlanId"
    savingsPlan ||--o{ savingsContract : "savingsPlanId"

    promotionCode ||--o{ promotionCodeRedemption : "promotionCodeId"

    project ||--o{ cloudResource : "projectId"
    externalService ||--o{ cloudResource : "serviceId"
    cloudResource ||--o{ usageMetrics : "resourceId"

    users {
        string _id PK "id column"
        string sub UK "OIDC subject; principal key"
        string email
        string firstName
        string lastName
    }
    organization {
        string _id PK
        string name
        string billingProfileId FK
    }
    organization_members {
        string _id PK
        string organizationId FK
        string sub FK "users.sub"
        array roles "effective role = roles[0]"
    }
    project {
        string _id PK
        string name
        string status "ENABLED|DISABLED|SCHEDULED_FOR_DELETION|DELETE_IN_PROGRESS|DELETED"
        string statusBeforeDeletion "what a cancelled deletion restores"
        bool disabledByOperator "a billing resume, activation and opening leave it DISABLED"
        string organizationId FK
        string billingProfileId FK
        array memberships "embedded {sub, role}"
        array services "embedded {serviceId, provider, region, pool}"
    }
    billingProfile {
        string _id PK
        string organizationId FK
        string status "NEW|ACTIVE|SUSPENDED|SKIP"
        string currency
        string country
        string defaultCardId FK "creditCard"
        string identityValidationId FK
    }
    bill {
        string _id PK
        string billingProfileId FK
        string status "OPEN|SENT|PAID"
        array items "embedded line items"
        object billingCycle "startDate, endDate"
    }
    accountCredit {
        string _id PK
        string billingProfileId FK
        decimal amount "live spendable balance"
        string currency
    }
    accountCreditTransaction {
        string _id PK
        string billingProfileId FK
        string billId FK "nullable"
        string status "PENDING|SUCCESS|FAILED|CANCELLED"
        decimal amount
    }
    collectTransaction {
        string _id PK
        string billingProfileId FK
        string billId FK
        string creditCardId FK
        string status "PENDING|SUCCESS|FAILED|CANCELLED"
        decimal amount
    }
    creditCard {
        string _id PK
        string billingProfileId FK
        string tokenId "gateway payment-method id"
        string panMasked
        time tokenExpirationDate
    }
    promotionalCredit {
        string _id PK
        string billingProfileId FK
        string code "redeemed code value"
        decimal remainingAmount
        time expirationDate
    }
    suspension {
        string _id PK
        string billingProfileId FK
        string status "IN_PROGRESS|SUSPENDED|RESOLVED"
        array notifications
    }
    savingsPlan {
        string _id PK
        string name
        bool available
        array savingSchedule
    }
    savingsContract {
        string _id PK
        string billingProfileId FK
        string savingsPlanId FK
        string status "ACTIVE|EXPIRED|CANCELLED"
        int durationMonths
    }
    pricePlan {
        string _id PK
        string name
        bool enabled
        string accessMode "PUBLIC|SCOPED"
    }
    pricePlanRule {
        string _id PK
        string pricePlanId FK
        string resourceType
        string timeUnit
        array prices "tiered attribute prices"
    }
    priceAdjustmentRule {
        string _id PK
        string pricePlanId FK
        bool enabled
        array tiers
    }
    promotionCode {
        string _id PK
        string code
        decimal amount
        string status "ACTIVE|DISABLED"
    }
    promotionCodeRedemption {
        string promotionCodeId FK
        string organizationId FK
        string billingProfileId FK
    }
    externalService {
        string _id PK
        string name
        string type "CLOUD|CPANEL|PAYMENT"
        string status "PUBLIC|PRIVATE|DISABLED"
        object secret "encrypted provider credentials"
    }
    cloudResource {
        string _id PK
        string projectId FK
        string serviceId FK
        string externalId "backing resource id"
        string type "SERVER|VOLUME|NETWORK|..."
        object data "type-specific"
    }
    usageMetrics {
        string _id PK
        string resourceId FK "cloudResource._id"
        object billingCycle
        object details "traffic MB"
    }
    identityValidation {
        string _id PK
        string billingProfileId FK
        string sub FK "users.sub"
        string status "PENDING|APPROVED|REJECTED"
    }
```

---

## Identity & tenancy

### `users`
The tenant principal, keyed by OIDC `sub`; a row is created on first user-init
(get-or-create by `sub`), only for a token of the customer realm (`auth.main`).

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | 24-char hex id (`id` column) |
| `sub` | string | OIDC subject; principal key (unique expression index on `doc->>'sub'`) |
| `email`, `firstName`, `lastName` | string | profile |
| `emailConfirmedAt` | time | email confirmation time |
| `emailClaimAt` | time | issue time of the newest sign-in token that told of the address; an older one changes neither the address nor its confirmation |
| `ssoAlias` | string | alias of the organization's identity provider to which the account is bound; absent for an unbound account |
| `guest` | object | optional `{organizationId, tenantId, objectId, homeTenantId, email}` recorded with `ssoAlias` at first sign-in. The normalized address stays fixed for invitations from that organization and its projects, even if the profile email changes. A guest's address never counts as confirmed for general use. |
| `identities` | array | federated identities, each `{sub, issuer, claims}` |
| `consent`, `tags` | array | consent records / labels |
| `customInfo`, `metadata` | object | free-form |

Referenced by `sub` from `organization_members`, `project.memberships[]`,
`project.owner`, `identityValidation`, `adminPermission`, and audit actors.

### `organization`
A customer tenant. Points at exactly one billing profile.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `name`, `description` | string | |
| `billingProfileId` | string FK → `billingProfile` | the org's billing profile |
| `customInfo` | object | free-form |

### `organization_members`
The user↔organization join with roles. A separate table (unique compound
expression index on `organizationId + sub`, plus a `sub` index for
membership-by-user lookups).

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `organizationId` | string FK → `organization` | |
| `sub` | string FK → `users.sub` | member |
| `roles` | array&lt;string&gt; | role names; **effective role = `roles[0]`** — built-in `OWNER`/`ADMIN`/`MEMBER`/`Basic` or a custom `roleDefinition` name |
| `joined` | object | set when the membership came from an accepted invitation (from v0.15.0): `invitation` (`organization` or `project`), `method` (how the member signed in to accept: a provider's alias, `local`, `token`), `invitedBy` (`users.sub` of the sender; absent for an invitation of the operator console), `at` |

### `access_grants`, `access_groups`, `access_group_members` and `access_signins`

All four documents carry `organizationId`. Except for `access_signins`, they also carry `createdAt`.

| Table | Fields and keys |
|---|---|
| `access_grants` | `principal` is `{type: user, id: sub}` or `{type: group, id: groupId}`. A user grant also has `membershipId`. `projectId` is absent for the whole organization; `resourceId` is present only for one server. `level`, optional `expiresAt` and `madeBy` describe the grant. The id is `gr_` plus the first 24 hex digits of SHA-256 over organization, project, resource, principal type and principal id, separated by NUL bytes. An absent id contributes an empty string. |
| `access_groups` | `id` (`grp_` and a random id), `name` (unique in the organization without regard to case, checked under the organization lock), `madeBy` and, for a provider mapping, `idpGroup` and `idpAlias`. |
| `access_group_members` | `id` is `groupId/membershipId`. The row has `groupId`, `sub`, `membershipId`, `addedBy` (`sso` for synchronized rows) and, for a provider membership, `signedInAt`. |
| `access_signins` | `id` is `organizationId/membershipId`. The row has `sub`, `claimsAt` (the newest applied token `iat`) and `signedInAt` (the latest accepted `auth_time`). It stores no token or group claims. |

Each organization can have 200 grants across all scopes, including expired grants.
A second `POST` for the same principal and scope replaces the row under the same id,
including `madeBy`, `createdAt` and the optional end time. The write and its
`ACCESS_GRANT` audit event commit together. `expired`, `inherited` and principal
names and addresses are computed for the response, not stored in the grant.

A new `organization_members` id on rejoining prevents reuse of an old user grant
or group membership. Removing a member deletes both and their `access_signins` row. Moving or deleting a project
deletes its project and server grants. Organization deletion removes all four kinds of row. Provider deletion clears
mapped members, mappings and sign-in rows in the same transaction as the provider document, after its alias is
retired. Synchronization also holds the organization lock and commits the sign-in row, membership changes and their
audit event together.

### `project`
A workspace inside an organization; the unit cloud resources attach to.
Memberships and attached services are **embedded** JSON arrays.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `name`, `status` | string | status ∈ `ENABLED`/`DISABLED`/`SCHEDULED_FOR_DELETION`/`DELETE_IN_PROGRESS` |
| `organizationId` | string FK → `organization` | |
| `billingProfileId` | string FK → `billingProfile` | optional direct link (usually inherited via the org) |
| `owner` | string FK → `users.sub` | deprecated but still stored: the creator, written once at create and never updated. A customer route that answers the project document (`/api/v1/project/...`; the list of projects carries no `owner`) carries the stored value while that user holds `OWNER`, else the first `OWNER` membership; when the project has none, the stored value while that user is still in `memberships`, and no `owner` key otherwise. The operator routes answer the stored row |
| `memberships` | array | embedded `{sub, role}` (role `OWNER`/`MEMBER`) |
| `services` | array | embedded attached-service docs, one per provider. Proxmox: `{serviceId → externalService, provider: "proxmox", region, pool}` (`project/bootstrap.go`); ceph-s3: `{serviceId, provider: "ceph-s3", region, rgwUid}`. |
| `scheduledForDeletionAt` | time | deletion grace timer |
| `registryEmptied` | object | internal: for each container registry (by `serviceId`) the last repository that the running deletion is done with; the next sweep goes on behind it |
| `registryPushesUntil` | time | internal: until when a push into the project's container registry can still end, recorded before a right to push is given; the deletion waits for it. Absent when none was given, or an older version gave it |
| `billingStoppedAt`, `billingStoppedPayer`, `billingPayerSince` | time, string, time | internal: when the project last left `ENABLED`, the billing profile that paid then (set by the trigger `project_stop_payer`), and when the profile that pays began to ([billing.md](billing.md#what-is-rated-and-what-is-not)) |

### `projectInvite`
A pending invitation to a project. **Runtime doc** (no struct). Carries an
`expiresAt` timestamp expression index; because Postgres has no TTL index, expiry
is enforced app-side — a `DeleteMany({expiresAt: {$lt: now}})` purges stale rows
on lookup, and each invite is `+24h`.

| Field | Type | Meaning |
|---|---|---|
| `email` | string FK → `users.email` | invitee, trimmed with ASCII letters in lower case (from v0.15.0); query key of `GET /mine` |
| `projectId` | string FK → `project` | |
| `token` | string | lookup token (UUID): finds the invitation, admits only the invited proven address |
| `expiresAt` | time | expiry (lazy-purged) |
| `invitedBy` | string → `users.sub` | who sent it (from v0.9.0): besides a project admin, the one who may list and revoke it, and whose right is checked again at accept. Absent on older rows and, from v0.15.0, on an invitation of the operator console |
| `invitedByOperator` | bool | true for an invitation of the operator console (from v0.15.0): records no sender, not checked again at accept |

---

## Billing

### `billingProfile`
The billing hub — the identity a bill is issued to and the anchor almost every
financial table references. Rich address/tax/company fields plus embedded config
sub-docs.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `organizationId` | string FK → `organization` | owning org |
| `status` | string | `NEW` / `ACTIVE` / `SUSPENDED` / `SKIP` |
| `email`, `firstName`, `lastName`, `phone` | string | contact |
| `currency` | string | billing currency |
| `company`, `companyName`, `vatCode`, `taxPayer` | bool/string | tax identity |
| `address`, `city`, `county`, `country`, `zipCode` | string | billing address |
| `defaultCardId` | string FK → `creditCard` | default payment card |
| `identityValidationId` | string FK → `identityValidation` | KYC record |
| `projectProvisioningQuota` | object | `{enabled, limit}` project cap |
| `suspensionConfiguration` | object | auto-suspension policy (balance/due-date) |
| `pricePlanConfig` | object | `{pricePlanIds[] → pricePlan, includePublicPricePlans}` |
| `taxConfiguration` | object | `{disableAutomaticTaxCalculation, taxRuleId → taxRate}`; on without a rule = no tax |
| `activationConstraints` | array | passed activation gates `{source, passedAt}` |
| `activatedAt` | time | activation time |

### `bill`
A billing-cycle invoice for a profile. Line items and applied credits are
**embedded**. Replaced whole, so every writer holds the profile's advisory lock.
Nothing enforces one bill per profile and cycle except that lock.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `billingProfileId` | string FK → `billingProfile` | |
| `status` | string | `OPEN` → `SENT` → `PAID` |
| `invoiceCurrency` | string | |
| `billingCycle` | object | `{startDate, endDate}` |
| `items` | array | embedded `BillItem`s (per resource: `resourceId`, `projectId`, `resourceType`, `netAmount`, `timeUnits`, `appliedPricePlanRules[] → pricePlanRule`) |
| `adjustments` | array | savings-contract / price-adjustment deductions (carry `contractId → savingsContract`, `priceAdjustmentRuleId → priceAdjustmentRule`) |
| `appliedAccountCredits` | array | `accountCreditId → accountCredit` applications |
| `appliedPromotionalCredits` | array | `promotionalCreditId → promotionalCredit` |
| `collectedAmounts` | array | `collectTransactionId → collectTransaction` |
| `taxRates` | array | the `taxRate`s the bill was issued with, `[]` for no tax; absent on an open bill. A bill issued before 0.17 gets them at the first start of 0.18 |
| `dueAt`, `sentAt` | time | lifecycle timestamps (older rows may also carry an unread `lockedAt`) |

### `accountCredit`
A spendable prepaid-balance document (a deposit becomes credit).

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `billingProfileId` | string FK → `billingProfile` | |
| `initialAmount`, `amount` | decimal | original / live remaining balance |
| `currency` | string | |
| `invoiceSeries`, `invoiceNumber`, `invoiceCurrency`, `invoiceExchangeRate` | string/decimal | invoice metadata |

### `accountCreditTransaction`
The deposit / add-funds ledger — each attempt to top up a balance (via card,
bank transfer, or admin).

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `billingProfileId` | string FK → `billingProfile` | |
| `billId` | string FK → `bill` | when the deposit targets a bill |
| `orderId` | string FK → `order` | originating order |
| `externalId` | string | gateway payment-intent / bank-transfer id |
| `status` | string | `PENDING` / `SUCCESS` / `FAILED` / `CANCELLED` |
| `amount`, `grossAmount`, `exchangeRate` | decimal | |
| `paymentGatewayId`, `invoiceGatewayId` | string FK → `thirdPartyIntegration` | |
| `accountCredit` | object | embedded snapshot of the credit it created |
| `metadata` | object | e.g. `savingsContractId`, `saveCardForFutureUse` |

### `promotionalCredit`
Credit minted by redeeming a promotion code; drawn down as bills apply it.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `billingProfileId` | string FK → `billingProfile` | |
| `code` | string | the redeemed `promotionCode.code` **value** (not its id) |
| `initialAmount`, `remainingAmount` | decimal | granted / live balance |
| `expirationDate` | time | sentinel `9999-01-01` means never expires |

### `suspension`
The auto-suspension state machine for a profile (dunning).

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `billingProfileId` | string FK → `billingProfile` | |
| `status` | string | `IN_PROGRESS` / `SUSPENDED` / `RESOLVED` |
| `notifications` | array | dunning notices sent `{suspensionLimit, balance, sentAt}` |
| `suspendedBy` | string | who made the suspension when it was not the job itself (an operator); the job does not end such a one by itself |

### `savingsPlan` & `savingsContract`
`savingsPlan` is the catalog offer (commitment tiers, targets); `savingsContract`
is a profile's active commitment against a plan. The admin "contracts for a plan,
with their profile" listing is served by a hand-written `LEFT JOIN` from
`savingsContract` onto `billingProfile` (see the aggregation note above).

**savingsPlan**

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `name`, `description`, `available` | string/bool | |
| `targets` | array | `{resourceType, filters}` covered resources |
| `savingSchedule` | array | duration/amount tiers (`durationMonths`, upfront/no-upfront tiers) |
| `accessMode` | string | `PUBLIC` (default) / `SCOPED` |
| `billingProfiles` | array | who a `SCOPED` plan is offered to, `{billingProfileId}`; none = nobody |

**savingsContract**

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `billingProfileId` | string FK → `billingProfile` | |
| `savingsPlanId` | string FK → `savingsPlan` | |
| `status` | string | `ACTIVE` / `EXPIRED` / `CANCELLED` |
| `durationMonths`, `startDate`, `endDate` | int/time | term |
| `discountRate`, `monthlyCommittedAmount` | decimal | |
| `paidUpfront` | bool | |
| `orderId` | string FK → `order` | purchasing order |

### `identityValidation`
A KYC/identity record for a profile (defined in the billing domain).

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `billingProfileId` | string FK → `billingProfile` | |
| `sub` | string FK → `users.sub` | |
| `country`, `status` | string | status `PENDING` / `APPROVED` / `REJECTED` |

---

## Payments

### `creditCard`
A saved payment method (gateway token, never raw PAN).

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `billingProfileId` | string FK → `billingProfile` | |
| `tokenId` | string | gateway payment-method id (`pm_…`) |
| `panMasked` | string | masked card number |
| `tokenExpirationDate` | time | validity (no explicit status field) |
| `paymentGatewayId` | string FK → `thirdPartyIntegration` | |
| `metadata` | object | always stored (even empty `{}`) |

### `creditCardTransaction`
Card-registration (setup-intent) attempts.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `billingProfileId` | string FK → `billingProfile` | |
| `externalId` | string | gateway SetupIntent id |
| `status`, `errorMessage` | string | |
| `amount`, `exchangeRate` | decimal | |
| `paymentGatewayId`, `invoiceGatewayId` | string FK → `thirdPartyIntegration` | |

### `collectTransaction`
A charge that **collects** an outstanding bill from a saved card.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `billingProfileId` | string FK → `billingProfile` | |
| `billId` | string FK → `bill` | bill being collected |
| `creditCardId` | string FK → `creditCard` | card charged |
| `orderId` | string FK → `order` | |
| `externalId` | string | gateway payment id |
| `status` | string | `PENDING` / `SUCCESS` / `FAILED` / `CANCELLED` |
| `amount`, `grossAmount`, `exchangeRate` | decimal | |
| `metadata.operationId`, `metadata.operationAmount` | string | a payment an operator recorded: the id of the request and the amount it named, empty for the whole rest |
| `paymentGatewayId`, `invoiceGatewayId` | string FK → `thirdPartyIntegration` | |

### `bankTransfer`
A manual bank-transfer deposit awaiting operator approval. **Runtime doc** (no
struct).

| Field | Type | Meaning |
|---|---|---|
| `status` | string | `PENDING` → `APPROVED` / `REJECTED` |
| `accountCreditTransactionId` | string FK → `accountCreditTransaction` | the deposit txn (lookup key) |
| `billingProfileId` | string FK → `billingProfile` | |
| `paymentGatewayId` | string FK → `thirdPartyIntegration` | |
| `referenceNumber` | int | transfer reference |
| `billId`, `invoiceNumber` | string | the bill it pays, if any |
| `savingsContractId`, `savingsPlanName` | string | the upfront savings contract it pays, if any |
| `fullName`, `grossAmount`, `currency`, `comments` | string/decimal | |

---

## Pricing

### `pricePlan`
A plan of rating rules, scoped to service providers.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id or config slug |
| `name`, `enabled` | string/bool | |
| `accessMode` | string | `PUBLIC` / `SCOPED` |
| `serviceProviders` | array | `{serviceId → externalService, region}` scoping |

### `pricePlanRule`
One rule under a plan: how a resource type's usage attributes become money.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `pricePlanId` | string FK → `pricePlan` | |
| `name`, `resourceType`, `timeUnit` | string | rule scope + cadence |
| `applyMethod` | string | `ADD_TO_TOTAL` / `OVERWRITE_TOTAL` |
| `prices` | array | `{attributeName, tiers:[{from,to,value}]}` tiered pricing |
| `filters` | array | attribute predicates selecting matching resources |
| `modifiers` | array | attribute-derived multipliers/adders |

### `priceAdjustmentRule`
A tiered discount/surcharge applied on top of a plan.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `pricePlanId` | string FK → `pricePlan` | |
| `name`, `enabled`, `description` | string/bool | |
| `targets` | array | `{resourceType, filters}` |
| `tiers` | array | `{startAmount, modifier:{operator, asPercentage, value}}` |

### `taxRate`
A tax rate table by jurisdiction and audience.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `name`, `country`, `state`, `level` | string | jurisdiction; `level` audience = `BUSINESS_ONLY` / `CONSUMERS_ONLY` / `ALL` |
| `rateLevels` | array | `{level, percentage}` |
| `startDate`, `endDate` (+ `…Enabled`) | time/bool | validity window |

---

## Cloud

### `externalService`
One provider record: a Proxmox VE cluster, a Ceph RGW, a Kamaji or DBaaS
management cluster (or a payment/cPanel connection). The `secret` sub-document is
encrypted at rest.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `name` | string | |
| `type` | string | `CLOUD` / `CPANEL` / `PAYMENT` |
| `status` | string | `PUBLIC` / `PRIVATE` / `DISABLED` |
| `defaultPricePlan` | string | default plan for the service |
| `config` | object | provider document; `config.provider` ∈ `proxmox` / `ceph-s3` / `rustfs` / `truenas` / `powerdns` / `kamaji` / `dbaas` / `sandbox` / `registry`. Registry: `region`, `regions`, `services{registry}`, `registry{host, defaultQuotaGiB, functions}` (one provider per host; `functions`: the sandbox machines can reach it). RustFS: `bucketSizes{reason, since, at}` while the services sync has no size for a bucket ([cloud-integration.md](cloud-integration.md#when-a-rustfs-store-gives-no-sizes)). Proxmox: `region`, `regions`, `services{compute,network,volumev3,image}`, `apiUrl`, `tokenId`, `fingerprint`, `insecureTls`, `poolPrefix`, `network{defaultZone, zones, publicNetworks, cidrPool, blockedCidrs, isolation, evpnController, applyGuard}`, `networkChanges{ok, reason, at}`, `networkApplied{since, at}`, `tenantPath{ok, nodes, reason, at}`, `storageProfiles`, `defaultStorageProfile`, `capabilities{detectedAt, storages}`, `storageClasses{<storage>: {class, suggestedClass}}`, `storageHeadroomPct`, `backupStorage`, `importStorage`, `templates`, `gpus`, `overcommit`, `reservedPlatformMemory{<node>: MiB}` (written by a platform run only), `metrics{source}`, `provisioning.quota{…}` (full shape: [cloud-integration.md](cloud-integration.md#the-proxmox-provider-document)) |
| `secret` | object (encrypted) | Proxmox: `tokenSecret`; ceph-s3: `adminAccessKey`, `adminSecretKey`; registry: `signingKey` (Ed25519, PKCS#8 PEM), `pullKey` (32 random bytes, base64); Prometheus credentials when configured |

Referenced by `cloudResource.serviceId`, `cloudDownload.serviceId`,
`externalResourceProvider.externalServiceId`, `pricePlan.serviceProviders[]`,
`project.services[].serviceId`, `pvePublicIp.serviceId`.

`region` of a Proxmox provider is set once. The other kinds, except `powerdns`, name the Proxmox provider they belong to:
`config.cluster.proxmoxServiceId` (`kamaji`), `config.sandbox.proxmoxServiceId` (`sandbox`) or
`config.proxmoxServiceId` (the rest); a `kamaji` row without `config.cluster.pveApiUrl` may serve every one and name none; a row of another kind that a managed-services installation registered belongs to the
installation's ([Several Proxmox clusters](cloud-integration.md#several-proxmox-clusters)).

### `cloudResource`
The cache mirroring one Proxmox (or RGW / Kamaji / DBaaS) resource. `data` is
type-specific (the `type` discriminates its shape); `updatedAt` is the
optimistic-concurrency key, and cache upserts run under a row lock inside
`WithTx`. Per-type resource counts are served by hand-written `GROUP BY` queries
over this table (not the filter DSL).

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id (internal cache id) |
| `projectId` | string FK → `project` | owning project (internal) |
| `serviceId` | string FK → `externalService` | source provider |
| `externalId` | string | backing resource id: VMID (server, template), lease id (rented physical server), `volid` (volume), vnet name (network), firewall group (security group), bucket name, project id (container registry), zone name with the final dot (DNS zone on PowerDNS), `<zone id>/<projectId>` (DNS zone at Cloudflare) |
| `userId` | string FK → `users` | for user-scoped resources (keypairs) |
| `type` | string | `SERVER`, `BAREMETAL_SERVER` (a rented physical server, from its delivery to its return or the fault of its port: the shape of a `SERVER` with the machine class as flavor; no virtual machine quota), `VOLUME`, `IMAGE`, `KEYPAIR`, `NETWORK`, `SECURITY_GROUP`, `FLOATING_IP`, `LOAD_BALANCER`, `APP`, `BUCKET`, `SHARE`, `DNS_ZONE`, `KUBERNETES_CLUSTER`, `DATABASE_CLUSTER`, `SANDBOX`, `SANDBOX_SNAPSHOT`, `FUNCTION`, `REGISTRY` (what the project has stored in a container registry: `{usedBytes, measuredAt, sizes: [{at, gb}]}`, `sizes` being the changes of the billed size in the last 7 days, one row per project and registry), `RUNNER_POOL` (the quota a GitHub runner pool holds: `{name, minIdle, servers, vcpus, ramMb, diskGb}` of its maximum), `RUNNER_STANDBY` (one billed window of an active pool, archived when it ends: `{name, poolId, flavorId, minIdle, vcpus, ramMb, diskGb}`, the size being that of one VM; no quota) |
| `region`, `availabilityZone` | string | placement |
| `data` | object | type-specific resource detail. Of a DNS zone at Cloudflare: `zone {name, status (ACTIVE, PENDING, NO_ACCESS), nameservers, backend: "cloudflare", zoneId, credentialId → dnsCredential}`; a project has one such row for each `zoneId` |
| `data.pveNetworkSpeed` | string | Managed Proxmox `SERVER` only. The current cards show `"none"` (no cards), `"0"` (unlimited), a common whole Mbps value such as `"100"`, or `"mixed"` (different or unrecognized rates). A failed read keeps the previous observation only for the same `data.pveUUID`. |
| `data.server.networkMbps` | integer | The observed speed when all cards have the same positive whole Mbps limit. Neither speed field is a billing attribute. |
| `pausedBySuspension` | bool | a suspension walk paused this VM and no resume has read it back yet; a resume touches only these. A sync keeps it |
| `createdAt` | time | immutable (set on insert) |
| `updatedAt` | time | optimistic-lock compare key |

### `APP` resources and app tables

An `APP` cloud row has external ID `app-<12 hex digits>`. `data.app` holds the name, version, public
form values, networks, role sizes and server row IDs, status, progress and outstanding tasks. It has no
price or quota of its own. Its servers, disks and public addresses count as usual.

- `app_offer`, keyed by manifest name, records `enabled`, `updatedAt` and `by`. A missing row means off.
- `app_bundle`, keyed by the SHA-256 digest of the compressed archive, stores `name`, `version` and the
  base64 archive. Installs of the same content share one immutable copy across releases.
- `app_instance`, keyed by the app ID, links `projectId`, `serviceId`, `rowId` and `bundle`. It keeps the
  caller, run and certificate renewal progress, DNS replacement choices and consumed one-time keys.
  `run.heldAt` marks a suspension through server resume. For server locks, `run.busyAt` starts the current
  wait and `run.busyFor` counts the time already excluded from step deadlines, in nanoseconds.
  `form` (secret fields), `generated` and `log` are sealed separately with `keyId` and authenticated
  against the project, app and field. They never enter the cloud row or its history. The runner sets
  `opened` after writing the public and project firewall rules for every role, before publishing DNS.
  An already installed app without this field counts as opened.
- `app_mail_grant`, keyed by app ID, links the project, service, app row and name, mail domain, gateway
  host name, VM number and UUID, and both public addresses. `wanted` means direct delivery. `state` is
  `ASKED`, `ALLOWED` or `REFUSED`, with `askedAt` and the operator's `by`, `note` and `decidedAt`.
  A change to `wanted`, `state` or `uuid` increments `rev`. `doneRev`, `doneUuid` and `open` record the
  last completed write to the gateway's firewall, even if the mailbox server is missing. A revision or
  UUID mismatch means a write is pending.
  `ptr` and `ptrAt` cache the reverse lookup for one minute. Deletion removes the grant, not the address holds.
- `app_mail_address`, keyed by `<app id>-<role>`, records the allocation ID and exact `createdAt`, project,
  service, network, IP, mail domain, gateway and webmail names, and the resolver endpoints chosen by the
  operator. A replaced allocation keeps its old note under an ID with a timestamp suffix. On release, the
  matching `pvePublicIp` becomes `nic: mail-hold`, `serverId: mail:<app id>`, with an empty `projectId`.
  The note records `heldSince`, the most recent DNS check (`checkedAt`), and either what still points to it
  (`points`) or when checks started finding it clear (`clearSince`). The note keeps the original project for
  quota; the hold outlives app and project deletion and is not billed.

`data.app.roles` names each server by its row ID and, once a run has read them, by VM number (`serverId`), SMBIOS
`uuid` and exact address allocations (`addresses`: allocation ID and `createdAt`). A delete goes by these, never by
the number alone, and takes a role out of the list only when its server, disks and addresses are gone. The public
address of a role is in `addresses` from the create on, and in `publicIp` only once it is on the server.

A VPN app has three more fields, each absent in other apps:

- `data.app.vpn`: what the last good run left in effect, as `appliedNetworkIds`, `appliedCidrs`, `appliedVersion` and
  `preparedOverride`. What the customer wants is in `data.app.values`.
- `app_instance.run.vpn`: what one run works with, as `networkIds`, `cidrs` and `node`.
- `app_instance.vpn`: the last known state between two requests, as `status`, `statusAt`, `device`, `account` and
  `signIn` (`operationId`, `mode`, `result`). It never holds a sign-in link, a credential or guest output.

### A `SERVER` row whose create failed

Until it is deleted or a day has passed, the row (external ID `pc-build-…`, status `ERROR`) also has:

- `data.createFailure`: the code the create job ended with.
- `data.createUncertain`: `true` when a VM may be left.
- `data.createBuild`: `{name, vmid, uuid, started}`, with `createUncertain` only. It is the clone's build name, its
  number (0: none was given), its UUID (empty until the clone ended) and the start of the attempt. It is absent when
  an earlier release ran the build and kept no UUID.

When such a row has gone to `cloudResourceHistory` before its create ended, the create writes the same fields there, so
that the delete of an app still finds the VM it has to remove.

### `cloudResourceHistory`
A soft-delete archive: when a cached resource is removed, a history row is
written (idempotent per `cloudResourceId`) so recreation can be detected and its last interval billed. A row of type
`SERVER_ADDON` is one ended snapshot or protection of a server that may still be there. It never had a
`cloudResource` row: its `cloudResourceId` is a made-up dedupe key (server id, kind, name, start), it has no
`externalId`, and `data.addonOf` is what references the server.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `cloudResourceId` | string FK → `cloudResource`; on a `SERVER_ADDON` row a key that references nothing | original id (dedupe key) |
| `data.addonOf` | string FK → `cloudResource` | `SERVER_ADDON` rows only: the server |
| `projectId`, `serviceId` | string FK | as on the resource |
| `externalId`, `type`, `region`, `data` | mixed | archived snapshot |
| `createdAt`, `deletedAt` | time | original create / archive time |

### `usageMetrics`
Per-resource, per-cycle usage (network traffic) ingested from the provider's
Prometheus-compatible metrics source; the input the traffic-billed rating rules
read.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `resourceId` | string FK → `cloudResource._id` | the cached resource (internal id) |
| `resourceType` | string | |
| `billingCycle` | object | `{startDate, endDate}` (lookup key with `resourceId`) |
| `details` | object | traffic in MB (incoming/outgoing, public/private, totals) as decimal-string money |
| `payerId` | string | the billing profile that paid when `details` was last written. It and `payers` are set by the trigger `usage_metrics_payer` |
| `payers` | array | `{payerId, until}`, oldest first: the billing profiles that paid earlier in this cycle, each with the totals at the move to the next one. Absent when the project did not move ([billing.md](billing.md#what-is-rated-and-what-is-not)) |

### `pvePublicIp`
One allocated public address on a Proxmox public network
(`internal/platform/project/publicip_pve.go`). The primary key
`serviceId/networkId/ip` is the race guard: two concurrent attaches cannot claim
the same address. The row is written with the provider's row locked, and only for an
address its config still offers. As long as it is there, no other Proxmox provider can be
given the address ([Several Proxmox clusters](cloud-integration.md#several-proxmox-clusters)).

A released address whose reverse name still stands in a zone of the portal stays as a hold: the same row with
`nic` `dns-hold`, `serverId` `dns` and an empty `projectId`. While the row is there, nobody gets the address on any public
network of the provider, and the provider cannot be deleted. A hold is in no quota and on no bill, and no release takes it. It goes in the transaction that removes the `dns_ptr` row of the address, or
with the next one after a failed try ([reverse names of released addresses](cloud-integration.md#reverse-names-of-released-addresses)).
An older version of the portal leaves the row as it is and does not give the address out on that network.

An address that mail still goes to is held too, with `nic` `mail-hold` (`app_mail_address` above says how long). If both reasons
hold one address, its row is a `dns-hold` until the name is gone and a `mail-hold` after that, and it goes back to the pool when
neither is left. A `mail-hold` counts in the quota of its old project and does not keep the provider from being deleted.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | `serviceId/networkId/ip` |
| `serviceId` | string FK → `externalService` | the Proxmox provider |
| `networkId` | string | the public network id (`config.network.publicNetworks[].id`) |
| `ip`, `prefix` | string, int | the address and its prefix length |
| `projectId` | string FK → `project` | empty for a hold |
| `serverId` | string | the server's `externalId` (VMID). `lb:<id>`: the public address of a load balancer pair. `app:<app id>/<role>`: taken by the create of an app whose server is not built yet; the app's run puts the VMID in its place before it plugs the address. `dns` or `mail:<app id>` for a hold |
| `nic` | string | the VM NIC holding it (`net1`); `dns-hold` or `mail-hold` for a hold |
| `beforeRow` | bool | optional: taken before its server was built, so a younger `SERVER` row does not mean that the VMID was used again |
| `rowId` | string | optional: the `SERVER` row it was allocated for; stays true when the number is another VM's |
| `vmGone` | bool | the portal destroyed the VM and the address still waits to go back to the pool; the minute sample tries again. Until then nobody gets the address, a new server with the same VMID does not hold it, and it has no `FLOATING_IP` row. Never set on an address that an app has on record: the app's delete frees that one. Without meaning on a hold, absent otherwise |
| `createdAt` | time | |

### `networkPeering`
A connection between two private networks (`internal/cloud/peering`), at one Proxmox provider or two. An ACTIVE row opens the
cluster firewall between the two networks as long as both are still what was agreed; it stores no rule and no route. A
connection that ended has no row.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id; also in the comment of the disabled firewall rule that marks an ended connection (`proxcloud:peering-ended:<id>`) |
| `pairKey` | string | both network ids, `<smaller>\|<larger>`; unique, so a pair has one row whoever asked |
| `requester` | object | the side that asked: `{projectId, serviceId, networkId → cloudResource, vnet, cidrs[]}`, with the ranges at the time of the request, sorted |
| `accepter` | object | the other side; only `projectId` and `networkId`, as typed, until it accepts, then complete |
| `state` | string | `PENDING` (waits for an answer), `ACTIVE`, `REMOVING` |
| `createdBy`, `acceptedBy` | string → `users.sub` | who asked and who accepted |
| `createdAt`, `expiresAt` | time | the request, and the end of its 7 days; an expired one cannot be accepted |
| `acceptedAt`, `appliedAt` | time | the acceptance, and when the rules were first confirmed at every location |
| `removingSince`, `withdrawnAt` | time | the start of the removal, and when the rules were read as gone. The row goes three minutes later |
| `problem` | string | `tunnel_down`, `unconfirmed`, or empty |
| `lastError` | string | for the operator; never in a customer's answer |

### `cloudDownload`
A short-lived (1h) tokenized download grant for an object-store object. The
document's `id` is the **hash** of the download token; the raw token is returned
once (for the `/api/v1/download/{token}` URL) and never stored, so a DB read
cannot reconstruct a usable token. Expiry is checked in code on lookup.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hash of the download token (the `id` column) |
| `type` | string | `internal/cloud/download.go`: `OBJECT` (the object download the bucket DOWNLOAD action issues) or `CONSOLE` (a server console session) |
| `serviceId` | string FK → `externalService` | |
| `projectId` | string FK → `project` | |
| `externalId` | string | the object key / resource id |
| `metadata` | object | per-type params |
| `expiresAt` | time | now + 1h |

---

## Platform

### `platformConfiguration`
The single per-deployment config the UI bootstraps from. The active doc has
`defaultConfiguration: true`.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `name`, `language` | string | |
| `branding` | object | logos, colors, favicon, theme, scripts; `showVersion` (boolean, unset = on): `/init` tells customers the portal's version. An update that leaves `showVersion` out keeps it |
| `regions` | array | `{serviceId → externalService, region, order}` display config |
| `dateConfiguration` | object | `{dateFormat}` |
| `projectProvisioningQuota`, `organizationProvisioningQuota` | object | `{enabled, limit}` platform-default project cap per organization, and organization cap per user; `limit` is a whole number, 0 or more (older rows can hold a fraction) |
| `loginConfiguration` | object | login/IdP UI config |
| `mailGatewayId`, `contactIntegrationId`, `segmentIntegrationId` | string FK → `thirdPartyIntegration` | wired integrations |
| `hiddenServices` | string[] | service slugs (e.g. `kubernetes`, `database`, `object-store`, `registry`) dropped from every tenant's `/init` menu; providers keep syncing |

### `auditEvent`
The audit log; written asynchronously after a successful mutation, and after a cloud resource create that was refused or failed (`CLOUD_RESOURCE_CREATE`, outcome `FAILURE`). A Proxmox server create that answered `202` writes its `CLOUD_RESOURCE_CREATE` event when its job ends: `SUCCESS` under the vmid, or `FAILURE` with the reason. A read that hands out a credential or a download link is an event too. Vault requests, including reads, record intent and outcome synchronously. No event holds a secret, a token or the source URL of an ISO.

Nothing deletes events. A read of an organization's or an account's log ends after 10 seconds with `422`; `from` and
`to` compare the `timestamp`, which the indexes hold, so a shorter period reads fewer events. An operator's read has no
such limit. An operator's search without an organization, project or account reads the whole table.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `timestamp` | time | event time |
| `requestInterface` | string | `CLIENT_AREA` / `USER_ACCOUNT` / `ADMIN_AREA` / `SYSTEM_JOB` / `VAULT_APP` / `VAULT_NATIVE` / `CSI_GATEWAY` / `LB_GATEWAY` |
| `eventContext` | string | `ORGANIZATION` / `PROJECT` / `USER` / `PLATFORM` |
| `action` | string | `CREATE` / `UPDATE` / `DELETE` / `ADD_MEMBER` / `REMOVE_MEMBER` / `CHANGE_ROLE` / `INVITE` / `CANCEL_DELETION` / `RUN` (an operator ran a job) / … |
| `resourceType`, `resourceId`, `resourceDisplayName` | string | affected resource |
| `changes` | array | `{field, oldValue, newValue}` diffs |
| `actor` | object | `{type, id, displayName, role, ipAddress, userAgent}`; `role` is the operator role an operator acted with, returned by the operator's audit routes alone |
| `organizationId`, `projectId` | string FK | scope |
| `outcome`, `errorMessage` | string | `SUCCESS` / `FAILURE` / `INTENT` (before a Vault operation); for a failed create `errorMessage` is what the caller was answered |
| `internalReason` | string | why a `FAILURE` happened, in the backend's own words (addresses, paths). Returned by the operator's audit routes alone: the organization and account readers never get it (`audit.Filter.Operator`) |
| `archived` | bool | always written |

### `order`
A provisioning/purchase order (paid via deposit or collect).

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | hex id |
| `billingProfileId` | string FK → `billingProfile` | |
| `netAmount`, `taxAmount` | decimal | |
| `items` | array | `{name, type, netAmount, taxAmount, resourceId, metadata}` |
| `status` | string | `CREATED` / `PAID` |

### `adminPermission`
The role of an operator ([auth.md](auth.md#operator-roles)). An account of the operator realm without a row holds every
permission, so a revoke keeps the row.

| Field | Type | Meaning |
|---|---|---|
| `_id` | string | what the role was given to: an e-mail address in lower case, or an account ID — the `id` column |
| `email` | string | |
| `role` | string FK → `adminRole.name` | a built-in or custom role; `REVOKED` gives nothing |
| `pending` | bool | true until the person signs in for the first time |
| `operatorSubs` | array | IDs of the operator-realm accounts that signed in under this row |

---

## Reference table (long-tail tables)

These are documented one-line here; most are seeded config or narrow runtime
records. Those without a dedicated Go struct are **runtime docs** whose schema is
inferred from read/write usage.

| Table | Struct? | Purpose / key fields |
|---|---|---|
| `roleDefinition` | yes | Per-org custom RBAC role: `{organizationId → organization, name, permissions[]}` (unique expression index on `organizationId+name`). Referenced by `organization_members.roles[]`. |
| `adminRole` | runtime | Platform-level custom admin role: `{name, permissions[], description}`. Built-in admin roles are code, not stored. Referenced by `adminPermission.role`. |
| `billingConfiguration` | partial | Singleton billing config (active doc `defaultConfiguration:true`): `baseCurrency`, `promotionCodesEnabled`, `mailGatewayId`/`invoiceGatewayId` (→ `thirdPartyIntegration`), `suspensionConfiguration`, `autoActivationFlow`, `provisioningSettings.promotionals[]`, `settings`. |
| `thirdPartyIntegration` | partial | A configured external integration (mail/payment/invoice/CRM/live-chat): `{name, thirdParty, category, config, secret}`. Referenced by many `*GatewayId`/`*IntegrationId` fields. |
| `messageTemplate` | yes | Named email template: `{key (unique), messageTitle, messageBody (Mustache), category, systemTemplate, disabled}`. System templates seeded at startup. |
| `customMenuItem` | runtime | Client-UI custom nav item: `{displayName, url, icon, renderMode, order}`. |
| `flavor` | yes | Admin flavor catalog for Proxmox (`internal/platform/pveflavor`; Proxmox has no flavors): `{_id = slug, slug, name, vcpus, ramMb, diskGb, storageProfile, gpuModel, gpuCount, active, orderNumber, networkMbps?, deletedAt?}`. `networkMbps` is absent until managed; 0 explicitly removes the limit. Deleting a managed flavor retains its last speed for tagged VMs, sets `active: false` and timestamps `deletedAt`. Only the speed lookup sees these documents. Other deletes remove the document. |
| `server_network_speeds` | yes | Operator-only Proxmox server override: `{_id = <serviceId>/<vmid>, serviceId, projectId, serverId, vmUuid, mbps, by, at}`. Zero means no limit. Only a matching project and nonempty VM UUID can use it. Returning to the flavor removes the record after a successful card readback. Provider sync removes it once the VM is proved gone or replaced, and project teardown removes it with the project. |
| `flavorCategory` | runtime | Catalog grouping of compute flavors: `{orderNumber, enabled, …}`. |
| `imageGroup` | runtime | Catalog grouping of images: `{categoryId → imageCategory, images[], orderNumber, enabled}`. |
| `imageCategory` | runtime | Top-level image category: `{orderNumber, enabled, bareMetal}`. |
| `instanceMetadataOption` | runtime | Configurable instance-metadata field shown at create time: `{key, type, displayName, enabled, userEditable, serviceIds[] → externalService, regions[], options[], numericRange}`. |
| `externalResourceProvider` | runtime | An external resource provider bound to a cloud service: `{name, url, externalServiceId → externalService, auths:[{hmacKeyId → hmac_keys}]}`. |
| `hmac_keys` | runtime | SigV4 / provider API key pair: `{_id: "pk…" access key (the id column), secretKey: the "sk…" signing secret, encrypted, description, createdAt}`. Used by the Admin API and MCP api-key auth. |
| `affiliateEntry` | yes | Affiliate/referral earning row: `{billingProfileId → billingProfile, amount, originAmount}`. |
| `reminderNotification` | yes | Scheduled reminder (e.g. savings-contract expiry): `{targetResourceId → savingsContract, messageTemplateId → messageTemplate, resourceType, status, notifications:[{daysBefore, sentAt}]}`. |
| `builtInInvoice` | runtime | A generated built-in invoice record: `{invoiceGatewayId → thirdPartyIntegration, createdAt, …}`. |
| `client_api_keys` | runtime | A customer's personal access token: `{_id: "pk…", secretHash (SHA-256 of the secret half), sub → users, description, scope (full/read), expiresAt}` (`pkg/auth/clientkey.go`). Separate from `hmac_keys`. |
| `deletedUsers` | runtime | The `sub` of each deleted user: `{_id: sub, deletedAt}`. A session token of such a sub is refused and makes no new `users` row. Creating a user with the same `sub` removes the entry. |
| `userCredential` | runtime | Local password credential of a user (bcrypt), from the admin reset-password path; logins themselves go through Keycloak. |
| `billingProfileValidation` | runtime | A billing profile's validation request that the admin Validations queue approves or rejects: `{billingProfileId, status (PENDING/APPROVED/REJECTED)}`. Made when a customer saves the billing details while the validation constraint is set. |
| `counters` | runtime | Per-year sequence docs; one atomic upsert mints the next invoice number. |
| `pdfTemplate` | runtime | Admin-editable PDF (invoice, statement) templates. |
| `org_identity_provider` | yes | An organization's SSO identity provider (its Keycloak IdP alias and settings) (`internal/platform/sso`). |
| `org_sso_domain` | yes | A verified email domain bound to an organization for SSO. |
| `sso_realm_mail` | yes | One document (`_id` = `customer`): the mail server ProxCloud wrote last to the customer realm of the Keycloak it installs, `{server, before}`, the password encrypted. A server in the realm that differs from it was set by hand (`internal/platform/sso/realmmail.go`). |
| `cephRgwCredential` | yes | A project's RGW user and S3 key on a Ceph object store: `{serviceId → externalService, rgwUid, accessKey, secretKey (encrypted)}` (`internal/cloud/cephcred`). |
| `kamajiAutoscale` | (no doc struct) | One document per Kubernetes provider on which a node group was ever set to autoscale: `{id → externalService}`, and one with the id `<provider id>/gpus` where one ever had GPUs, with a fixed size too. Written before the first such group, never deleted. Placements and quota checks read the management clusters of these providers only ([managed-k8s.md](managed-k8s.md#autoscaling-a-node-group)); the check of the GPU quota reads only those with the second document. |
| `templateNvidia` | yes | One job of **Add NVIDIA driver**, which makes a node or server template with the driver from a plain one: `{id (also the key of its durable job), payload {serviceId → externalService, node, os, variant, kubernetesVersion, baseVmid, baseName, buildVersion}, requestedBy, step, vmid (the made template), driver, packages, build, smoke, code, message, warnings, cleaned, gone, createdAt, updatedAt}` (`internal/templateupdates/nvidia.go`). `build` and `smoke` are the VMs of the job, `gone` marks a template that was deleted since. |
| `pveServerSeed` | yes | A server's cloud-init seed (user-data, metadata, network config; secrets encrypted), served at `/api/v1/nocloud/` (`project/nocloud_pve.go`). |
| `meterState` | yes | One provider's metering heartbeat (`_id` = serviceId) for the staleness alert, and in `unproved` the projects whose VMs the last samples could not prove, each with its own last good sample and the cause, and in `unobserved` the stale times of the last two months that are over (`internal/cloud/meter.go`). |
| `vmTaskEvent` | yes | One finished Proxmox task on a VM (`_id` = UPID): what `LIST_EVENTS` and the task-poll audit read. |
| `nicCounter` | yes | One public NIC's byte counters between samples, so a QEMU restart loses little (`internal/cloud/metrics/pve.go`). |
| `csiVolume` | yes | The CSI gateway's registry: which tenant cluster each disk belongs to (written before the disk) (`internal/cloud/csigw`). `sizeBytes` is a resize's target from the moment it is let through, which is `resizingAt`. |
| `csiGatewayCredential` | yes | A tenant cluster's CSI gateway credential (`csi@proxcloud!<clusterId>`): project, compute provider, pool, stores, the secret's SHA-256, `createdAt`, `revokedAt`, and `lastSeenAt`, the last authenticated call, written at most once a minute. |
| `csiTask` | yes | A PVE task the CSI gateway started for a cluster, so only that cluster may read its UPID. `sizeBytes` is a resize's target. `done` once it stopped, set by a poll, by the delete of a registered cluster or, for a resize, by the sync. Past `expiresAt` it cannot be polled, and it goes with the cluster's next task once it is `done`, and with the cluster's release. |
| `lb_certificates` | yes | A project's TLS certificate for its load balancers' `tls` and `https` listeners: `{id, projectId → project, name, subject, issuer, dnsNames, notBefore, notAfter, fingerprint, keyType, chainLength, file, createdBy → users, keyId, sealed, generation, updatedAt, status, source, acme {names, authority, keyType}, madeFor}`. The id stays and the content may be replaced: `generation` counts the contents (absent: one; the load balancer's row holds the one each appliance was seen with, `certGenerations`, and there under `since`, when the portal got one of them, the `heldSince` of `certificateWatch` in microseconds) and `updatedAt` is when the last one came. `status` is absent for a certificate in service; `ISSUING` and `WAITING` are of one that has no content yet, and then `sealed` is empty. `sealed` is the PEM chain and private key encrypted with the portal's encryption key and bound to `projectId` and `id`; no API returns it. `acme` is what the portal is to get by itself, absent for an upload, and `issued {names, authority, keyType}` what the content of now was ordered as: where the two differ an order is due (`cloud_cert_issue.go`). `source` is `acme` for a certificate that began that way or has content the portal got. `window {start, end, pick, answeredAt, askAgain}` is when the authority wants it renewed, the moment picked in that and when it last said so, `checkedAt` when the portal last knew that the content may be brought anywhere (`certificateWatch`), and `renewAsked` when customers asked for a renewal in the last 7 days. `revokeUpTo` is the last generation that somebody asked to have revoked, and `revoked` the last one that is: while one of them is the generation of now, the next content is due, and with `revoked` the one of now goes into service nowhere any more ([certificates.md](certificates.md#revoke)). `madeFor` is the owner in `certificatePlace` it was made for (`CertificateEnsure`), as `function-domain/<binding>` is for a function's custom domain; the certificate routes do not show one of those. Such a certificate goes with its last use, a listener among them: at once when a place gives it up, and by the maintenance job `certificatePlaces` when a listener does. Deleted with the project. A certificate of a Kubernetes cluster's Service (taken from the `kubernetes.io/tls` Secret the Service names) is a row of the same collection that belongs to no project: `projectId` is `lbc:<clusterId>`, `id` a SHA-256 of the cluster id and `secretHash`, `name` the Secret as `namespace/name`, `secretHash` the SHA-256 of the Secret's certificate and key; a Secret the upload check refused is a row with `refused` (the reason) and no blob. No project route reads or deletes such a row; it is deleted when no state of the cluster names its hash any more, and with the cluster. |
| `certificatePlace` | yes | One use of a certificate outside the project's load balancers, whose listeners name their certificates themselves (`internal/platform/project/cloud_cert_places.go`), today a function's custom domain and each role of an app that serves a certificate, with the owner `app/<app id>/<role>`: `{id, projectId → project, owner (`<kind>/<reference>`, one row per project and owner), kind, certificateId → lb_certificates, hosts (the names it is served under), createdAt (when it was bound to this certificate), revision (counts the certificates it was bound to), applied {certificateId, generation, file}, since, lastSeenAt, triedAt, error, deletingAt}`. `applied` is the version the place was last **seen** to run, and `since`, of a certificate the portal got, the `heldSince` of `certificateWatch` then, in microseconds: what was seen before the portal was away does not count; the maintenance job `certificatePlaces` asks it again while that is not the certificate's of now. It is cleared when the owner is bound to another certificate, and a writer records it only at the `revision` it began with. `deletingAt` is set before anything is taken away, and from then on nobody writes to the place; the row goes last. No key is in it. Cleared before its project is `DELETED`. |
| `dnsCredential` | yes | A DNS token of a project, or of the site itself (`projectId` is `site`, which no project id can be): `{id, projectId → project, name, provider, keyId, sealed, zones [{name, zoneId, nameServers, active, editable, checkedAt}], problem, createdAt, createdBy → users, checkedAt, probes, busyUntil}` (`internal/cloud/dnsnames`). `sealed` is the token encrypted with the portal's encryption key and bound to `projectId` and `id`; no API returns it. `probes` are test records `{zoneId, name, value, tries, at}`, stored before they are written and dropped once they are known to be gone; `busyUntil` (database time) is set while a check, a change or a cleanup runs and ends by itself after a crash, and `claim` names that run, so that one that outlived its time writes nothing. Deleted with the project, after its test records. |
| `dns_name` | yes | A DNS record that something in a project wants, and what the portal did for it: `{id, zone, projectId → project, owner, fqdn, type, kind, want, ttl, replace, values [{text, found}], ids, writing, sentAt, sent, added, replaced, old, state, message, there, instead, agree, createdAt, checkedAt}` (`internal/cloud/dnsnames`). `zone` is `powerdns/<name of the server in dns_server>/<zone>`, `cloudflare/<zone id>` whoever connected it, or `elsewhere/<projectId>` for a name in no zone the portal can write. `id` is a hash: of zone, name and type for a type with one owner, so that the primary key refuses a second one, and of the owner too for a shared type. Who waits for a record of somebody else has the second kind of id too, and so has a project at a name that belongs to the site, unless a record of its own stands there from before. `writing` is stored before a write and cleared after it; a value in it that does not stand there may still arrive for five minutes after `sentAt`, the time of the last write, and the row stays that long although nobody wants it any more. `sent` are the whole sets of that write on a PowerDNS server, from before it until it is known what became of it: meanwhile nothing else is written at the name. Owners are `cert/<id>` (the proof of a certificate, for the minutes of an order; in the site's zone as the project `site`), `app/<id>` (the records of an app in its project), and, for names the site gives out, `server/<id>`, `lb/<id>` and `app/<id>` of the project `site`, with the id of the `cloudResource`: the project that has it may get a certificate for exactly that name. `found` marks a value that stood there before. `ids` are the records at Cloudflare of the values that the portal wrote, by their text; the same text in another record is somebody else's. `added` are the terms put into somebody's SPF line, `replaced` whole sets that made room. `old` marks a record that is no longer in the owner's list and stays, without being written, until what takes its place stands. `there`, `instead` and `agree` are what the last look found in the way, the SPF line that would hold both, and whether agreeing settles it. A row without `want` is being released. Deleted with the project |
| `dns_server` | yes | The name of a PowerDNS server in the keys of `dns_name` and of the zone locks: `{id, name}` with an `id` of `server/<address>` and one of `provider/<serviceId>`. `name` is the id of the provider that was seen first, and stays when another provider of the server is added or removed, or when the address in a provider changes. One small row per provider and address, never deleted |
| `dns_lookup` | yes | How many domains a project looked up in the current minute, over all replicas: `{id: projectId, projectId → project, minute, count}`; the row `<projectId>/certificates` counts its checks of certificate names, and `<projectId>/reverse` its changes of reverse names. Deleted with the project |
| `dns_ptr` | yes | The reverse name of a public address: `{id: <serviceId>/<ip>, serviceId, networkId, ip, projectId → project, allocatedAt, name, remove, published, observed, listed, observedAt, before, pending {name, from, revision, sentAt}, kept, revision, state, message, forwardSeenAt, forwardOk, at, zone, contact, nameServers, askedAt, goneAt, ttl, createdAt, checkedAt}` (`internal/cloud/reversedns`). `name` is what the holder wants. The holder is `projectId` with `allocatedAt`, the `createdAt` of its `pvePublicIp` row, so an address that was released and taken again has another holder. `remove` are names that stood there, or may have, and have to go; a name that was only wished for is never one. One that is wanted again stays in it until it is written again or the public DNS answers clearly. Once its new record was sent, it is not taken out again while the answer to that is open. `pending` is stored right before a write to a zone and cleared with its answer, so a write without an answer is looked at again. The next try replaces only what `pending.from` says; while another name stands there, `pending` stays, with a zero `sentAt` when nothing was sent. `published` is what the zone had at last, `observed` the names of this row that the public DNS showed after they pointed at the address, `listed` all that it showed. `before` is the one name beside `published` that the wish may replace: what the public DNS showed at its first definite answer, or nothing. A name that comes to the address later is not overwritten. `goneAt` is when the names of `remove` had left the zone (for a held address whose zone was removed before that: when the public DNS had them no more), and `ttl` the longest time in seconds that a record of the row may be cached; 0 is not known, and then a day is waited. `kept` marks a name from before the portal served the zone. `askedAt` is when the operator marked the request to the address provider as sent. `revision` goes up with each change of the wish, and when a request that only removed names is done or gets the new name too, which also clears `askedAt`. It starts at the current time in microseconds, so a row that is made again never has an old one. A pass saves only on the revision and the `checkedAt` that it read. A released address or a deleted project empties `projectId` and `name`; the row goes when nothing is left in `remove` |
| `dns_reverse_network` | yes | Whether the addresses of a public network take reverse names: `{id: <serviceId>/<networkId>, serviceId, networkId, on, dnsServiceId, changedAt}`. `dnsServiceId` is the PowerDNS provider whose resolvers are asked; without one the public resolvers are. No row means off |
| `dns_reverse_zone` | yes | A reverse zone that the portal serves for a block of a public network: `{id, serviceId, networkId, block, zone, dnsServiceId, state, delegated, total, message, createdAt, liveAt, checkedAt, copiedAt, prior, sources}`. `prior` records the last copied PTR sets and portal edits by address. `sources` preserves the previous authorities and their answers for the final comparison before `LIVE` |
| `certificateOrder` | yes | One try to get a certificate from an ACME authority (`internal/acme`): `{id (also the key of its durable job), certificateId, projectId → project (or `site`), authority, names, domains (registered domains), keyType, baseGeneration, replaces → certificateOrder, exempt, windowEnd, try, failures, createdAt, since, triedAt, reason, fullDomain, message, records, nextTryAt, startedAt, txt [{fqdn, value, by, tries, landsUntil, removingUntil}], finalizingAt, endedAt, result, chain, notAfter, revocation {askedAt, at, tries, message, nextTryAt, endedAt, result}}`. `txt.by` is the id of the `dnsCredential` that wrote the value, absent when the names engine did: only who wrote it takes it out. No key is in it; `chain` is public. `revocation` is the receipt of a revocation somebody asked for: `at` is when it comes at the latest, and without `endedAt` it is open. Its `result` is `REVOKED`, or `EXPIRED` when the certificate ended first. The rows are the count for the authority's limits, which hold for all projects together, so **they are not deleted with their certificate or project**; `Engine.Sweep` removes them 30 days after the end of the try and of its certificate. Index on `certificateId`. |
| `acmeAccount` | yes | The account of a project, or of the site, at an ACME authority: `{id: <projectId>/<authority>, projectId → project, authority, directory, url, keyId, sealed, createdAt}` (`internal/acme`). `sealed` is the account key encrypted with the portal's encryption key and bound to `projectId` and `authority`; no API returns it. One per project, because an authority may skip the proof for a name the same account proved lately. Deleted with the project, or, while a `revocation` of one of its orders is open, which it signs, when that has ended. |
| `certificateWatch` | (no project) | One row, `{id: watch, seenAt, heldSince}`: `seenAt` is the last run of the maintenance job `certificates`. When it is more than an hour old, the portal was away or the database is a restored one, and `heldSince` is set: a certificate the portal got whose `checkedAt` is older goes to no place. |
| `certificateAlarm` | yes | What is wrong with a certificate now: `{id: <certificateId>/<generation>/<what>, certificateId → lb_certificates, projectId → project, generation, since, raisedAt, message, mails [{to, state, at}]}`. `<what>` is `ends/<days>`, `renewal` or `place/<kind>/<reference>`. Without `raisedAt` it is only watched. `mails` has every owner of now before the first mail goes, and of others only who got one. `state` is absent (not tried yet), `sending`, `sent`, `failed` or `skipped` (no mail server, or the template is off); all but `sent` are tried again after an hour. The row goes when it is no longer true, and with the project. |
| `workload_rules` | yes | A workload that may act as a service account without a stored key (`internal/platform/project/workload_rules.go`): `{id: wi_<24 hex>, organizationId → organization, projectId → project, serviceAccountId → service_accounts, kind (kubernetes, github), clusterId → cloudResource, namespace, account, repository, repositoryId, branch, madeBy → users, createdAt, lastUsedAt, lastRefusedAt, lastRefusal}`. `clusterId`, `namespace` and `account` belong to a `kubernetes` rule; `repository`, `branch` and `repositoryId`, which the first exchange writes, to a `github` rule. Counts only while the project is in `organizationId`. Deleted with the account and the project, and when the project moves. Its tokens are rows of `access_tokens` with `source: workload` and `madeBy: workload:<id>`. |
| `sandbox_api_keys` | yes | A project's E2B sandbox API key: `{id: sha256(key), projectId → project, serviceId → externalService, sub (its creator) → users, name, hint, lastUsedAt}` (the key itself is shown once). `serviceId` is the sandbox provider it works on; absent while the project has none, and on a row from before v0.18 until the API writes it ([managed-sandbox.md](managed-sandbox.md#51-keys)). |
| `registry_tokens` | yes | A login of the container registry: `{id: sha256(token), projectId → project, registryId → externalService, kind (user, cluster, build), name, hint, push, sub (the member who made a user token) → users, repository, tag (a build's only), serviceId (a cluster's only) → externalService, refId (a build's attempt, or a cluster's external id), namespace (a cluster's only), createdAt, expiresAt, lastUsedAt}` (the token itself is shown once; a cluster's is only in that cluster, in the Secret `proxcloud-registry`). Older tokens and build logins have no `registryId`. Revoking a token deletes its hash and keeps one `revoked` row per project and registry, with no login or member details. All rows go with the project, a cluster's login also when a member deletes the cluster. The row of a cluster that a sync found gone stays until somebody revokes it; the token service refuses its token. |
| `registry_cleanups` | yes | An image of the container registry that is to be deleted because its last tag was: `{id: <serviceId>/<repository>@<digest>, projectId → project, serviceId → externalService, repository, digests (the image, then what is inside it), createdAt, lastChecked? (Unix milliseconds)}`. Written before the tag goes. The `registryUsage` job tries the least recently checked candidates first. The deletion of a project moves its rows to `registry_teardown_cleanups`. Deleted with the project. |
| `registry_teardown_cleanups` | yes | What the deletion of a project still has to remove from a container registry. Same fields as `registry_cleanups`, without `lastChecked`. A row with `tag` and no `digests` (`id: <serviceId>/<repository>:<tag>`) is a tag that the registry answers `500` for; `createdAt` says since when. Written before the tag of an image goes, and kept until what is attached to the image is gone too. A table of its own, as the cleanup job in older API replicas would forget the rows. The `registryUsage` job takes a row only when the deletion of its project has ended without it. Deleted with the project or the managed registry. |
| `registry_function_build_cleanups` | yes | A separate queue for function build images, invisible to the ordinary cleanup job in older API replicas. Same fields as `registry_cleanups`, plus `functionRegistryHost`; `digests` holds only the build manifest. A candidate stays until the manifest is gone, after checking that no writer, reference or tag still needs it. Deleted with the project or the managed registry. |
| `sandbox_templates` | yes | A project's custom sandbox template and its builds (the E2B template API), and its snapshots (`kind: snapshot`). `serviceId` is the sandbox provider it is on, written like that of a key. A name is unique for each project and provider. |
| `sandbox_context_uploads` | yes | A build context that is being uploaded: `{id, projectId → project, bytes, until}`. `bytes` counts for the project's 10 GiB of contexts until the upload ends; past `until` the upload is cut off and the row counts no more. Deleted when the upload ends, and with the project. |
| `sandbox_paused` | yes | A paused sandbox: its saved custom resource and the snapshot it resumes from (E2B pause, autoPause, autoResume). |
| `coding_tasks` | yes | A coding task (`internal/coding`): `{id, projectId → project, serviceId → externalService, title, agent, model, keyId → coding_keys, createdBy → users, startKey, startHash, repositoryId, repository, branch, base (commit), minutes (as asked for), runMinutes (what the provider's limit left of them in this turn), turn, state, reason, startedBy → users (who sent the last message), sandboxId, startSeconds, dispatched, stopAsked, deadline, pollFailedAt, change {turn, digest, files, added, deleted}, draftDigest, draftTitle, draftAt (start of the current attempt), commitAt, pull {number, url, branch, commit, baseMoved}, createdAt, updatedAt, revision}`. Releasing a refused draft clears `draftDigest` and `draftAt` but keeps `draftTitle` and `commitAt` for a retry of that change, unless GitHub confirmed that there is no branch. `startKey` is a hash of project, caller and `Idempotency-Key`, unique with `projectId`; `startHash` is keyed with the portal's encryption key. The three `coding_` tables are made only where coding tasks are switched on, and a project's rows go when it is deleted, also after they were switched off. |
| `coding_texts` | yes | A text of a turn: `{id, projectId → project, taskId → coding_tasks, turn, kind (message, answer, patch, error), at, sealedBy, sealed}`, one for each turn and kind. `sealed` is encrypted with the portal's encryption key and bound to project, task, turn and kind: moved to another row it does not open. |
| `coding_keys` | yes | An API key of a model vendor: `{id, projectId → project, name, kind (anthropic, openai, openrouter, deepseek), createdBy → users, createdAt, sealedBy, sealed}`. `sealed` is the value, encrypted the same way and bound to project, id and kind; no API returns it. |
| `functions` | yes | A serverless function ([managed-functions.md](managed-functions.md)): `{id: fn-<16 hex>, projectId → project, serviceId → externalService, region, name, host, image, port, cpuMillis, memoryMi, env, command, args, secretNames, secretsVersion, registryAuth {server, username, version}, imageFollow {tag, paused, revision}, minInstances, maxInstances, idleSeconds, concurrency, currentDeploymentId, deployingId, resumedId (the rollout in progress, once the deploy sync has started it again), finishingUntil (while one caller brings the function in line with a settled rollout; past it that caller counts as dead), deploySeq, lastError, suspended, instances, lastInstances, lastActiveAt, runningSince, stoppedAt, endedIntervals}`, plus the sealed values `secrets` and `pendingSecrets` (`{keyId, sealed, setAt}` per name) and `registryPassword`, `pendingRegistryPassword`: each sealed with the portal's key and bound to project, function and name, and never part of an answer. Unique indexes on `(projectId, name)` and on `host`. Each function has one `cloudResource` row of type `FUNCTION`, written in the same transaction as the record. |
| `function_deployments` | yes | One rollout of a function: `{id, functionId → functions, projectId, seq, the snapshot it ran (image, port, size, env, command, args, secretNames, secretsVersion, registryAuth), imageDigest (what its instances ran, for a rollback), registryId → externalService (the platform's registry that holds the image, for one of the project's own: the image has the tag `proxcloud-<id>` there; it goes from the record of a failed deployment with that tag), pinning (that tag is not there yet, and nothing of the deployment was applied), unpin (the deployment is no longer shown and goes once that tag is gone), rollbackOf, state (DEPLOYING, ACTIVE, SUPERSEDED, FAILED), message, createdAt, finishedAt}`. No value of a secret. Ten are kept per function, the one that serves, and until the next deployment the one that a rollback went back to. Index on `functionId`. |
| `function_hosts` | yes | Every function host ever issued: `{id: the host, functionId, projectId, createdAt}`. Never deleted, so a URL is not handed to another function. |
| `function_domains` | yes | One optional custom hostname per `functionId`, with a random 128-bit `id`, `projectId`, `serviceId`, timestamps and a reason code. Drafts reserve no name. A direct CNAME to `xfd-<id>.<public-zone>` proves the hostname for a globally unique `claim`. Limits: 5 bindings per project including drafts, 32 claims per provider. A retiring row stops counting 15 minutes and 10 seconds after `deletingAt`, but holds its claim until removed. Project teardown waits for these rows before removing DNS and certificate resources. No keys or certificate contents. |
| `shedLock` | (lock pkg) | Cross-fleet job lock so a scheduled job runs once across pods: `{_id: lock name (the id column), lockUntil, lockedAt, lockedBy}`. Claimed in one statement — `INSERT … ON CONFLICT (id) DO UPDATE … WHERE lockUntil ≤ now` (a live lock fails the WHERE guard → 0 rows → not acquired). |
| `updateCheck` | (no doc) | A plain table with one row, for the [update check](update-check.md): `{install_id (random UUID), enabled, notice_dismissed, next_at, last_at, last_result, latest_version}`. A new row is due at once, so the first request leaves at the first start (the column default of `next_at`, 24 hours later, is from v0.17 and no INSERT uses it); the id outlives restarts, moved pods and upgrades; the daily claim is one `UPDATE … WHERE next_at <= clock_timestamp()`, and the request leaves in a second transaction that holds the row while `enabled` is true, so that the switch and a request cannot cross. A site that is off from its first start, or a build without a signing key, has no row. |
| `server_use` | (no doc) | A plain unlogged table with the last CPU, memory and uptime of each running Proxmox server, for the [project metrics](api.md#project-metrics) and never for a charge: `{service_id → externalService, external_id (VMID), uuid (the VM's own), project_id → project, at, cpu (0 to 1 of all vCPUs), vcpus, mem, maxmem (bytes), uptime (seconds)}`, primary key `(service_id, external_id)`, no foreign keys (`internal/cloud/server_use.go`). Made only with `PROXCLOUD_PROJECT_METRICS_ENABLED=true`, and emptied at the first start without it. Another relation of that name is never read or written to. Each pass of `pveStateSync` removes rows older than 10 minutes, those of a deleted project among them. After a crash or a failover of the database it is empty until the next pass. |

---

## Coverage notes

- **Documented with field-level detail (38):** `users`, `organization`,
  `organization_members`, `access_grants`, `access_groups`, `access_group_members`, `access_signins`,
  `project`, `projectInvite`, `billingProfile`, `bill`,
  `accountCredit`, `accountCreditTransaction`, `promotionalCredit`, `suspension`,
  `savingsPlan`, `savingsContract`, `identityValidation`, `creditCard`,
  `creditCardTransaction`, `collectTransaction`, `bankTransfer`, `pricePlan`,
  `pricePlanRule`, `priceAdjustmentRule`, `taxRate`, `externalService`,
  `cloudResource`, `cloudResourceHistory`, `usageMetrics`, `pvePublicIp`, `networkPeering`, `cloudDownload`,
  `platformConfiguration`, `auditEvent`, `order`, `adminPermission`,
  `promotionCode` / `promotionCodeRedemption` (below).
- **In the reference table (17):** `roleDefinition`, `adminRole`,
  `billingConfiguration`, `thirdPartyIntegration`, `messageTemplate`,
  `customMenuItem`, `flavor`, `flavorCategory`, `imageGroup`, `imageCategory`,
  `instanceMetadataOption`, `externalResourceProvider`, `hmac_keys`,
  `affiliateEntry`, `reminderNotification`, `builtInInvoice`, `shedLock`.
- **Stored as runtime documents (no dedicated struct), schema inferred from
  usage:** `projectInvite`, `bankTransfer`, `promotionCode`,
  `promotionCodeRedemption`, `flavorCategory`, `imageGroup`, `imageCategory`,
  `instanceMetadataOption`, `customMenuItem`, `externalResourceProvider`,
  `hmac_keys`, `builtInInvoice`, `thirdPartyIntegration` (partial struct),
  `billingConfiguration` (partial struct). Every field listed for these is one
  the code demonstrably reads or writes.
- **`promotionCode` / `promotionCodeRedemption`** (runtime docs):
  `promotionCode` = `{code, amount, description, creditValidityDuration,
  validFrom, validUntil, targetOrganizationIds[] → organization, status}`;
  `promotionCodeRedemption` = `{promotionCodeId → promotionCode, organizationId
  → organization, billingProfileId → billingProfile, source}` (dedup on
  `promotionCodeId + organizationId`). Redemption mints a `promotionalCredit`
  carrying the code **value**. The sign-up credits of an organization are recorded here
  too, with `promotionCodeId: SIGN_UP_CREDITS` and the owner's `sub`.
- `identityValidation` lives in the billing domain (the KYC package holds only
  provider seams). Mail/CRM/KYC/live-chat have no own tables — their runtime
  state is a `thirdPartyIntegration` or (for KYC) `identityValidation`.
</content>
</invoke>
