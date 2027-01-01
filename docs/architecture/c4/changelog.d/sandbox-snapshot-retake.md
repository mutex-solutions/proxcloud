## 2026-12-31: release unused sandbox image references before launch

**What changed:** Native and E2B creates check the runtime proof before namespace setup and consume it only after admission, just before applying the Sandbox resource. A refusal can cancel the unused proof and release the pending pin. When the cluster definitely refuses the Sandbox resource itself (for example its ResourceQuota), nothing was stored, and the used proof is settled the same way. An uncertain apply still retains the pin. Snapshot waiters and the build sync job use the capture deadline to detect an abandoned replacement with no assembly pod.

**Why:** A quota refusal, by the product or by the cluster, used to leave an unknown pin. A replacement could also change the selected image during launch or keep the previous default unavailable after a restart.
