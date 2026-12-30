## 2026-12-31: bounded worker drain acknowledgment (#1508)

**What changed:** An optional, separately installed validating webhook runs `lb-controller` in admission-only mode. On a scoped first ProxmoxMachine DELETE it checks a management-derived identity through the existing authenticated LB gateway. A regular paired apply records both appliances' acknowledgment. The gateway reads stored evidence only; no synchronous callbacks into the admitting cluster, extra Proxmox requests, Machine writes or finalizers.

**Why:** The holder alone can keep a Service ready while the standby still selects the departing VM. An abandoned CAPI hook could permanently stall deletion. Admission always allows and has a hard fail-open timeout.

**Views updated:** C4 code, load balancer gateway and controller.
