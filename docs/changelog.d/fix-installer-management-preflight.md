### Changed

- The installer checks management VM placement and storage on Proxmox and checks for clock skew above 250 ms between management servers. These checks warn without blocking non-HA installs. `mgmt.ha: "on"` is not available yet.
- k3s server settings now live in a config drop-in. Upgrades move equivalent settings out of the systemd unit without a separate restart; a changed setting restarts one server at a time. A server whose restart would cost etcd its quorum, because another one is down, keeps what it runs and the installer says so.
- Stage 25 checks every VM ID of `mgmt.vm` first and stops without a change when one belongs to a guest that is not a management VM.

### Fixed

- The installer prefers the first healthy management API and skips unavailable SSH hosts. It joins new servers to the existing cluster rather than bootstrapping beside it, and gives the server it works from the kubeconfig of the services cluster. Portal URLs and non-HA gateway addresses do not move.
