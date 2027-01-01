## 2026-12-31: Bound the disk a sandbox and a snapshot may take

**What changed:** Sandbox pods request 1 GiB of `ephemeral-storage` and are limited to 10 GiB. A sandbox whose pod failed for good (condition `Finished` of its custom resource) is read as ended: the portal records the end and the reason on the resource and suspends it, so that no new pod starts; its row is `DELETED` with both, and the cluster removes it 10 minutes later. A snapshot's CPU, memory and GPU are kept with its build and become the template's once that build is ready. The check of a snapshot's layer counts the unpacked bytes and refuses more than 20 GiB.

**Why:** The disk of a sandbox machine is shared by customers. Nothing bounded what one sandbox wrote, a failed pod was shown and billed as running until its timeout, and a snapshot's size was only known compressed.

**Diagrams updated:** none.
