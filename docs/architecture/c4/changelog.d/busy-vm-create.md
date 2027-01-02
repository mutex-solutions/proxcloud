## 2026-12-31: builds wait for a busy VM

**What changed:** `Service.WhenFree` (`internal/cloud/pve/busy.go`) repeats one step of a server build while Proxmox refuses it for a lock of the VM, its storage or a firewall file, or while the node does not answer. Before each repeat it checks that the number still holds the same VM. `CreateServer`, the seed step and the load balancer's public card use it. The clone loop, the rebuild job and the image job send a step again that ended on such a lock. A volume create sends its write up to three times, and only while the VM has no new disk. `Client.StartVM` marks the answer of a node that began no task for a start: the build, the rebuild job and the restart after a restore, rollback or resize send the start again after a look at the VM. A server that was made and did not start has the reason in `data.server.fault`. A seed has one CD for all its tries: the seed artifact journal records a hash of its files until it is attached, and keeps a write whose task is out of sight open until that task is seen to end.

**Why:** Such a refusal wrote nothing and ends by itself, but it ended an accepted create in `ERROR`. Only a definite refusal or the end of the create's time does that now.

**Diagrams updated:** None. Updated the code view.
