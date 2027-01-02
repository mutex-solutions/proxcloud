## 2026-12-31: work on load balancers goes on after a stop

**What changed:** The row of a tenant's load balancer has `unsettledSince`, set by every stored change, the end of the create job and a pass that leaves something, and cleared by the pass that finds the balancer in order. The maintenance job `loadBalancerResume` (`Handler.ResumeLoadBalancers` in `cloud_lb_resume.go`, every 30 seconds) starts `lbRetry` for those rows and for rows in `BUILD`, and ends the expired early removal of a cluster's worker. The maintenance job `pausedServers` (`billingCloudSuspender.ResumeEnabled` in `cmd/api`, every minute) resumes servers still marked as paused in an enabled project.

**Why:** The loops that follow a balancer live in the memory of one process. After a stop only the 15-minute services sync went on with it. The create job stays as it is: it covers neither changes nor replaces, and its end is what clients wait for.

**Diagrams updated:** none.
