## 2027-01-02: a balancer does not wait for a clone that was cut off, and keeps an appliance whose host is down

**What changed:** `Service.RemoveLBCreateSlot` (`internal/cloud/pve/building.go`) ends the slot of a clone that has no recorded UUID once Proxmox runs no clone of its source any more (`Client.interruptedClone`), and names the VM to the operator. `VMLeftError.CloneOnly` marks a build that ended at its clone, and the balancer does not record such a VM as `left`. `Handler.lbOnlyCloned` tells such a VM in an older row by the address it never got. `lbReplaceStep` stops before it takes out an appliance whose host is down or does not answer for it. `lbHostDown` refuses the delete while any VM with the balancer's tag is on a host that is down. `lbApplyPair` holds back a cluster's released addresses while there is an appliance that the row does not name (`lbLeft`).

**Why:** Proxmox puts a clone into its pool at the end, so one that a host's crash cut off stays hidden and locked for ever. An appliance on a host that is only cut off from the cluster runs on with the balancer's address.

**Diagrams updated:** None. Updated the code view.
