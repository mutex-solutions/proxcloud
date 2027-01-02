## 2026-12-31: Volume rows after an action are read from the one server it changed

`VolumeSyncProvider.ListReadable` reads each VM by itself, and only the named ones when the caller says which VM it changed. It no longer takes the proof of the project's whole VM inventory, so another server that is being created, renamed or locked does not leave a new volume without its row and id. It only adds and updates rows. `List`, which the reconcile uses to archive rows, keeps the whole proof.

**Diagrams updated:** None.
