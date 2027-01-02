## 2027-01-02: a balancer's delete removes unfinished clones

**What changed:** `lbDestroyVM` (`internal/platform/project/cloud_lb_pair_pve.go`) removes a VM that has the balancer's tag and still has its build name with `pve.RemoveBuild`, and frees its addresses. `lbDestroy` takes such clones before the appliances. `pveDeleteLoadBalancer` does not look at the row's `replacing` mark any more: a replace at work holds the build lock, which `lbDestroyIdle` asks.

**Why:** The general server delete refuses a VM under a build name, so a clone that a stopped replace left blocked the delete after the appliances were gone. The caller holds the balancer's build lock, so the clone is not one that another replica is still building.

**Diagrams updated:** None.
