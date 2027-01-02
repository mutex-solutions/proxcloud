## 2026-12-31: ISO removal per project and a sweep for cut image imports

**What changed:** `pve.Service.MediaUnreferenced` takes the project that owns the ISO. For a project's ISO, a lock counts only in the project's own pool, and an unreadable guest in another project's pool does not count. A catalog ISO still needs every guest unlocked and readable. A lock that leaves the config whole (`lockKeepsConfig`) counts for neither. Its error (`MediaHeldError`) names the guest for the log and the operator. `Service.RemoveImportFiles` deletes the files of cut image imports by their name: the services sync takes those older than any import, the project teardown takes all of them under the project's import lock. `RemoveStaleBuilds` also takes the VM or template of a cut import, whose name now carries its time. `LockImageImport` uses the short renewed work lock. In the teardown, media that cannot go yet keep the project but no longer its networks, seeds and addresses.

**Why:** One server with a left-over lock stopped the ISO removal of every project on the provider and held whole projects in deletion. Files of cut imports had no record and no sweep.

**Diagrams updated:** The server create sequence in the code view.
