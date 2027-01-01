## 2026-12-31: A delete proves that a VM is gone

**What changed:** `pve.Service.VMGone` (`internal/cloud/pve/gone.go`) is the one proof that a VM is gone: `GET /cluster/nextid` says that its number is free, or the token sees another guest under it. The inventory's row retirement used this rule already and now calls it. `ResolveVM` calls it before it answers "no VM", so every delete and action on a server, image or volume has it. A hidden VM gives `VMUnseenError`, a 409 for the customer. `lbDestroy` and the replace of appliances check all appliances (`lbUnreached`), and the project teardown checks all rows of a Proxmox provider (`RowsGone`), before they change anything. The delete of a network or a security group checks the project's servers the same way (`pveServersSeen`). The teardown stores its reason in `provisionFailures`.

**Why:** Proxmox filters the VM list by what the token may see. A delete that read a missing VM as a deleted one gave its row, addresses and bill away while the VM ran on.

**Diagrams updated:** none. No new component, route or grant.
