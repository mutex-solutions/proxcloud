## 2026-12-31: Limit public Vault connections and check network isolation inputs

- Vault chart 0.5.2 tracks concurrent connections by source IPv4 address before TLS. The portal checks the immutable workload configuration against the applied chart version, including earlier versions.
- Provider saves and installer preflight validate isolation lists before conversion to firewall rules. Platform setup reports invalid stored lists even without a live cluster check.
- The installer keeps SSH host keys for the VMs it creates in the site inventory, separate from operator-managed hosts. Stage 50 streams the CSI configuration to the Kubernetes client.
