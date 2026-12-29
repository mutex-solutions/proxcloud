### Upgrade notes

- **Installer sites with `mode: split`: run `make upgrade` and then `make backup-key`.** The first lets the portal give each
  project a backup key of its own, within 15 minutes and without a restart of a database. The second gives the old key,
  which every database held, a new secret; it stops and changes nothing while a database still needs the old one. See
  `docs/install.md`, "The key of the backup bucket".
- **Database providers with an object store of your own:** a note on the provider's page now says when all databases hold one
  backup key. On RustFS set `config.database.backup.adminApiUrl`, `secret.backupAdminAccessKey` and
  `secret.backupAdminSecretKey`; the address has to be the store that `config.database.backup.endpoint` names. An address
  without the two keys is refused. For Ceph RGW, AWS S3 and other stores nothing changes: offer databases there only to
  projects that may see each other's backups.

### Security

- **Each project's databases have a backup key of their own on the installer's object store.** Before, all of them held the
  key of the whole backup bucket, and that key could also delete backups under governance retention. Now the portal makes one
  user for each project. It reaches the folders of that project's databases only and never gets past the retention. Bucket, prefix and the
  chain of backups stay as they are. The names of other files in the bucket can still be listed, not read
  (`internal/cloud/dbaas/backup_keys.go`, `internal/cloud/client/objectstore_rustfs.go`,
  `installer/playbooks/60-register.yml`, `installer/playbooks/47-backup-key.yml`).
