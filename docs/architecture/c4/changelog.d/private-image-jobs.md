## 2026-12-31: Resume private image creation on the server worker

The project API queues `pve.image.create/v1` with a pending image row, disk reservation, create receipt and `pveImageBuild` journal in one transaction. The server worker checkpoints Proxmox writes under its lease and verifies the clone marker and UUID on recovery. An interrupted build no longer depends on its original request to publish the template. The worker promotes the row and settles quota, audit and job acknowledgement atomically.
