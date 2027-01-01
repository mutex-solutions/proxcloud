### Fixed

- **Server backups:** when Proxmox could not label a new backup, the create failed but the archive stayed on the backup
  storage, where nobody could see, count or delete it. The portal now deletes that archive.
- **S3 keys:** a key create that ran beside another one of the same name was told that the key exists and should be
  rotated. It now says that another request is changing the key.
- **Sign-up credits:** an owner whose organization had its credits before 0.20.0 and was deleted since got them again with
  a new organization. They come once, as documented.
- **GPU quota:** a cluster whose create was not confirmed could count its GPUs twice for up to half an hour, and other
  requests were refused. They count once.
- **Restore with `config.volumeIdentity` on:** a restore was refused with "still moving" when a volume had no UID yet.
  A restore that was known to have failed left the volumes with a UID held, and every later restore was refused.
- **Servers that the portal starts again after an interrupted resize, rollback or restore:** one failed read
  from Proxmox before the start, or a start that could not be followed, ended the attempts and the server stayed off. The next sync now
  tries again.
