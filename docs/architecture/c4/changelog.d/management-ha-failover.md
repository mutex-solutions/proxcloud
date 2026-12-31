## 2026-12-31: Management HA failover settings and ingress handoff

- Stage 40 applies CloudNativePG operator election and HTTP/2 settings in HA, and applies the instance HTTP/2 settings after database expansion. The primary fencing lease is unchanged.
- Stage 60 registers both active public ingress addresses in full HA. Peer firewall proposals, installation overlap checks, and managed-service platform access validation use both addresses. Older registrations still use the legacy scalar address.
