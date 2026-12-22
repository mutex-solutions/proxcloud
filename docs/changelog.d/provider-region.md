### Upgrade notes

- **Check provider regions before upgrading** (#1148, `internal/platform/externalservice/externalservice.go`).
  Set `config.region` to the region the provider's projects are already bound to. Check that sync is enabled there.
  Use `PUT /api/v1/admin/service/{id}` with `{"config":{"region":"<name>"}}`. On existing Proxmox, Kubernetes
  and database providers the console's Region field is read-only and can show a different region from the one in use.
  If the bindings disagree, review those projects before upgrading: no single choice matches them all. This read-only
  query lists providers without a choice among several regions or with a whitespace-only setting, and their bindings:

  ```sql
  WITH providers AS (
    SELECT id, doc->>'name' AS name, doc#>'{config,regions}' AS regions,
           CASE WHEN jsonb_typeof(doc#>'{config,region}') = 'string' THEN doc#>>'{config,region}' END AS region
    FROM "externalService"
  ), bindings AS (
    SELECT p.id AS project_id, s->>'serviceId' AS service_id, s->>'region' AS bound_region
    FROM "project" p, jsonb_array_elements(CASE WHEN jsonb_typeof(p.doc->'services') = 'array'
                                              THEN p.doc->'services' END) s
  )
  SELECT id, name, project_id, bound_region FROM providers LEFT JOIN bindings ON service_id = id
  WHERE coalesce(region,'') ~ U&'^[\0009-\000D \0085\00A0\1680\2000-\200A\2028\2029\202F\205F\3000]*$'
    AND (region <> '' OR (SELECT count(*) FROM jsonb_object_keys(
         CASE WHEN jsonb_typeof(regions) = 'object' THEN regions END)) > 1)
  ORDER BY id, bound_region, project_id;
  ```

  Without a nonblank `config.region`, the provider uses the first region by name where its sync service is enabled
  (`compute` for Proxmox). For sandbox any enabled service counts. If none qualifies, the first name wins. A service
  switch can still move that choice until you set `config.region`.

  **Setting the region does not repair existing rows or change project bindings.** Sync skips a row when only its
  region differs. Even a manual project sync can leave it unchanged indefinitely. After setting `config.region`, run
  this read-only query for that provider (replace `<id>`). It lists server and database rows that disagree with the
  effective region and gives the total count:

  ```sql
  SELECT r.id AS resource_id, r.doc->>'projectId' AS project_id, r.doc->>'type' AS type,
         r.doc->>'region' AS stored_region, e.doc#>>'{config,region}' AS effective_region, count(*) OVER () AS affected
  FROM "cloudResource" r JOIN "externalService" e ON e.id = r.doc->>'serviceId'
  WHERE e.id = '<id>' AND r.doc->>'type' IN ('SERVER', 'DATABASE_CLUSTER')
    AND r.doc->>'region' IS DISTINCT FROM e.doc#>>'{config,region}'
  ORDER BY project_id, resource_id;
  ```

  There is no supported way to force a region-only repair in this release. After a resource's data changes and sync
  rewrites the row, rerun the query. The proposed follow-up is to have sync update rows when only the region differs.

  - Database restores stay blocked while the source row, project binding and provider region disagree.
  - One server with a different region in a Proxmox observation stops replication and high-availability incident
    detection for **every project on that provider**. Node and provider incident checks continue.
  - Placement skips workers still being built for tenant Kubernetes clusters created under another Proxmox region.
    A node can be overfilled. Let one cluster change finish before starting another on that provider.
  - New servers and databases start in the bound region. When sync rewrites a new or existing row, a region-specific
    price rule can start or stop matching and the charge can change once for that row.

### Fixed

- **Provider reads now agree on one region** (#1148). The admin API returns `400` when a create or a region edit leaves
  several regions without `config.region`. Unrelated edits still work (`internal/platform/externalservice/`:
  `externalservice.go`, `proxmox.go`, `kamaji.go`, `dbaas.go`, `sandbox.go`;
  `internal/platform/admin/externalservicemut.go`).
