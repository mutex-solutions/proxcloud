## 2026-12-31: Runner pool retirement and policy drain

- Record boot intent and retry delay in the runner ledger so restarts do not restart a VM's readiness window or bypass reservation backoff.
- Use the existing drain path for confirmed policy loss, with teardown scoped to the original installation and group IDs. Two confirmed installation losses allow cleanup of owned idle VMs without GitHub confirmation; late jobs on those VMs are marked lost.
