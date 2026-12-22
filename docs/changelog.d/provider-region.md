### Upgrade notes

- **Check multi-region providers before upgrading** (#1148). Without `config.region`, the effective region is now
  fixed: the first by name with any service enabled, or the first by name if none is enabled. When sync next rewrites
  a resource row, a region-specific price rule can start or stop matching and its charge can change once. Existing
  project bindings keep their region. To choose the region yourself, set `config.region` before upgrading. This
  read-only query lists affected providers:

  ```sql
  SELECT id, doc->>'name' FROM "externalService"
  WHERE (jsonb_typeof(doc#>'{config,region}') IS DISTINCT FROM 'string' OR doc#>>'{config,region}' = '')
    AND (SELECT count(*) FROM jsonb_object_keys(CASE WHEN jsonb_typeof(doc#>'{config,regions}') = 'object'
         THEN doc#>'{config,regions}' END)) > 1;
  ```

### Fixed

- **Provider reads now agree on one region** (#1148). The admin API returns `400` when a create or a region edit leaves
  several regions without `config.region`. Unrelated edits still work (`internal/platform/externalservice/`:
  `externalservice.go`, `proxmox.go`, `kamaji.go`, `dbaas.go`, `sandbox.go`;
  `internal/platform/admin/externalservicemut.go`).
