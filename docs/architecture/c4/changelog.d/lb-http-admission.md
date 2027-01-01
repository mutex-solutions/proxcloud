## 2026-12-31: Admit tenant HTTP rules and cookie sessions

**What changed:** `UPDATE_CONFIG` of a tenant load balancer takes HTTP rules and cookie sessions (`internal/platform/project/cloud_lb_http.go`, `cloud_lb_pve.go`). Under the balancer's lock it reads the row and the project again, requires the configuration as read when a policy exists before or after the change, and asks the row's own provider for the `load-balancer-http` offer when a rule or cookie is new. The offer and the project are checked again before the save. New and reordered named HTTPS rules and redirects need a certificate that is valid for the host now. The size check covers pending certificates and the encoded request.

**Why:** Two writers must not drop each other's rules, a closed offer must still allow every reduction, and a save must not send clients to a certificate they refuse.

**C4 updated:** `c3-components.md` (project cloud handlers), `c4-code.md` (`lbSpecOfRequest`, `Handler.pveLBUpdateConfig`).
