## 2026-12-31: ordered HTTP load balancer rendering

**What changed:** `internal/cloud/pve/lb.go` and `lbhttp_render.go` render checked HTTP and HTTPS listener rules as ordered backend selections. Fixed responses and HTTPS redirects use serverless backends. Cookie persistence uses the same member tokens on both appliances. No-policy configurations are unchanged.

**Why:** All actions must honor the same first-match order, and affinity must survive a reload or appliance switch without shared session state.

**C4 updated:** `c4-code.md` (C4.2a renderer).
