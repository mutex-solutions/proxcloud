### Upgrade notes

- **Check provider regions before upgrading** (#1148, `internal/platform/externalservice/externalservice.go`).
  Set `config.region` with `PUT /api/v1/admin/service/{id}` and `{"config":{"region":"<name>"}}`. Choose a region
  where sync is enabled. If bindings differ, use the first query to choose the region with the most bound projects;
  break ties with the fewest mismatched server and database rows. **Upgrade only if you can accept the remaining
  restore and incident risks below.** Otherwise wait for a supported repair.

  **Conflicting bindings:** This release cannot move a project's binding. Attaching the provider again changes
  nothing. Projects bound elsewhere cannot restore databases. Each new server they create can stop replication and
  high-availability incident detection for **all projects on that Proxmox provider** until sync rewrites its row.
  Node and provider checks continue.

  **Before choosing:** This read-only query lists affected providers and project IDs by bound region. `rows_elsewhere`
  counts server and database rows that would disagree with that choice. The read-only Region field on existing
  Proxmox, Kubernetes and database providers can show a different region from the one in use.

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
  SELECT id, name, bound_region, count(DISTINCT project_id) AS projects,
         array_agg(DISTINCT project_id) FILTER (WHERE project_id IS NOT NULL) AS project_ids,
         (SELECT count(*) FROM "cloudResource" r WHERE r.doc->>'serviceId' = providers.id
            AND r.doc->>'type' IN ('SERVER', 'DATABASE_CLUSTER')
            AND r.doc->>'region' IS DISTINCT FROM bound_region) AS rows_elsewhere
  FROM providers LEFT JOIN bindings ON service_id = id
  WHERE coalesce(region,'') ~ U&'^[\0009-\000D \0085\00A0\1680\2000-\200A\2028\2029\202F\205F\3000]*$'
    AND (region <> '' OR (SELECT count(*) FROM jsonb_object_keys(
         CASE WHEN jsonb_typeof(regions) = 'object' THEN regions END)) > 1)
  GROUP BY id, name, bound_region ORDER BY id, projects DESC, rows_elsewhere, bound_region;
  ```

  Without a nonblank `config.region`, the provider uses the first region by name where its sync service is enabled
  (`compute` for Proxmox). For sandbox any enabled service counts. If none qualifies, the first name wins. A service
  switch can still move that choice until you set `config.region`.

  **After setting the region:** Run this read-only query (replace `<id>`) and repeat when a project bound elsewhere
  creates a server. It lists mismatched rows and their total count. One observed server mismatch can stop detection.

  ```sql
  SELECT r.id AS resource_id, r.doc->>'projectId' AS project_id, r.doc->>'type' AS type,
         r.doc->>'region' AS stored_region, e.doc#>>'{config,region}' AS effective_region, count(*) OVER () AS affected
  FROM "cloudResource" r JOIN "externalService" e ON e.id = r.doc->>'serviceId'
  WHERE e.id = '<id>' AND r.doc->>'type' IN ('SERVER', 'DATABASE_CLUSTER')
    AND r.doc->>'region' IS DISTINCT FROM e.doc#>>'{config,region}'
  ORDER BY project_id, resource_id;
  ```

  Setting the region leaves existing rows unchanged. Even manual sync skips a region-only difference. There is no
  supported way to force a repair. Rerun the query after sync rewrites changed data. The proposed follow-up covers
  moving bindings and correcting rows whose only difference is the region.

  - Even with a matching binding, restores stay blocked if the source database row has a different region.
  - Placement skips workers still being built for tenant Kubernetes clusters created under another Proxmox region.
    A node can be overfilled. Let one cluster change finish before starting another on that provider.
  - New servers and databases start in the bound region. When sync rewrites a new or existing row, a region-specific
    price rule can start or stop matching and the charge can change once for that row.

### Fixed

- **Provider reads now agree on one region** (#1148). The admin API returns `400` when a create or a region edit leaves
  several regions without `config.region`. Unrelated edits still work (`internal/platform/externalservice/`:
  `externalservice.go`, `proxmox.go`, `kamaji.go`, `dbaas.go`, `sandbox.go`;
  `internal/platform/admin/externalservicemut.go`).
