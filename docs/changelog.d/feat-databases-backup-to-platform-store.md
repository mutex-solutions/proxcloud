### Added

- **Databases: PostgreSQL backups to the platform's internal object store, one limited user per project**
  (`feat(databases): back up databases to the platform's object store`). The platform BOM pins `database-cluster`
  0.5.3 (path-style base restore) and adds the CloudNativePG `plugin-barman-cloud` 0.8.1 component
  (`barman-cloud`, in `cnpg-system`, the same wave as `cnpg`; an upgrade adds it to an installed platform as class
  added). Its entry is in `deploy/platform/charts-mirror.yaml`; the BOM pin currently still names the upstream
  `https://cloudnative-pg.github.io/charts` repository with the upstream index digest, because the mirror does not
  serve `plugin-barman-cloud` 0.8.1 yet: per docs/ci-release.md, "A new version of a mirrored chart" (here a new
  chart in the mirror), an owner tags the merge commit on `main` `charts-mirror-v3` to publish it, and a follow-up
  pin change moves the component to `ghcr.io/mutex-solutions/charts-mirror` with the manifest digest of that run.
  With `spec.objectStore` enabled the register stage writes the Databases provider's `config.database.backup` block
  (`platformManaged: true`, endpoint the internal store's in-cluster Service in the BOM's internal store namespace,
  bucket `cnpg-backups`, prefix `projects`, `storeNamespace`, `adminApiUrl` `https://<s3 host>:9444`, path-style)
  and seals the internal store's admin credential in the row secret (`secret.backupAdminAccessKey` /
  `secret.backupAdminSecretKey`), never in config or any project namespace. Each project gets its own limited IAM
  user on the internal store (`cnpg-backup-<projectId>`, created or rotated when the project's first database
  needs a backup; policy scoped to `arn:aws:s3:::cnpg-backups/projects/<projectId>/*` plus `s3:ListBucket` with
  that prefix), its secret sealed per project in `dbaasBackupCredential`; backups land under
  `projects/<projectId>/<databaseId>`, and a project's backup Secret only ever holds that project's keys. The
  shared `cnpg-backup` user and `objectstore-backup` Secret from OS3 are gone: no project namespace holds a
  credential that can reach another project's backups. The egress fence (`config.database.egressFence`) admits
  the internal store's namespace (`config.database.backup.storeNamespace`, derived from the BOM) on 9000/TCP and
  the CNPG barman-cloud plugin server (`cnpg-system`, 9090/TCP); an operator-configured store behind the fence
  stays refused by `dbaas.Config.Validate`, and `platformManaged` counts only beside `config.platformInstallationId`.
  That refusal is surfaced as a `configNotes` row on the provider read. Adopting a row without a backup block
  (object storage off) clears the stored `config.database.backup` and its secret keys. Without object storage, or
  before the store's credential exists, the database provider carries no backup block as before.
