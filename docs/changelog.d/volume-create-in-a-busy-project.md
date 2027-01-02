### Fixed

- **Volumes in a busy project:** while other servers of the same project were being created, renamed or deleted, a volume
  create could answer `200` without an `id`, and the name given to the volume was lost. This also happened in 0.19.1. The
  create now answers with the `id` and keeps the name. Extending, attaching, detaching and changing the type of a volume,
  and resizing a server, update the volume's entry in such a project too. An attach to another server and a change of
  type can still take up to a minute to answer there.
- A volume create whose disk was made but could not be recorded, because Proxmox or the database stopped answering, is now
  a `502` that says not to create the volume again. It was a `200` without an `id`. On a server that is locked by another
  operation the create is refused with `409` before a disk is made.
- A volume action that is refused before it changes anything, such as an attach to a server that is still being created,
  answers at once. It could take a minute.
