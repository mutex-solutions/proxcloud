### Upgrade notes

- **Check provider regions before upgrading** (#1148, `internal/platform/externalservice/externalservice.go`).
  Set `config.region` to the region the provider's projects are already bound to. Check that sync is enabled there.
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
  WHERE coalesce(region, '') ~ '^[[:space:]]*$'
    AND (region <> '' OR (SELECT count(*) FROM jsonb_object_keys(
         CASE WHEN jsonb_typeof(regions) = 'object' THEN regions END)) > 1)
  ORDER BY id, bound_region, project_id;
  ```

  Without a nonblank `config.region`, the provider uses the first region by name where its sync service is enabled
  (`compute` for Proxmox). For sandbox any enabled service counts. If none qualifies, the first name wins. A service
  switch can still move that choice until you set `config.region`.

  Project bindings stay unchanged. A different provider region blocks database restores. Proxmox incident checks
  stop trusting a project's server inventory while a server row has a different region. New servers and databases
  start in the bound region. When sync rewrites a resource row, including a new one, a region-specific price rule
  can start or stop matching and the charge can change once for that row.

### Fixed

- **Provider reads now agree on one region** (#1148). The admin API returns `400` when a create or a region edit leaves
  several regions without `config.region`. Unrelated edits still work (`internal/platform/externalservice/`:
  `externalservice.go`, `proxmox.go`, `kamaji.go`, `dbaas.go`, `sandbox.go`;
  `internal/platform/admin/externalservicemut.go`).
