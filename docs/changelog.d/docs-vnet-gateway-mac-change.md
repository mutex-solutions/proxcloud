### Fixed

- **The installer enables gateway MAC announcements on `simple` Proxmox sites** (#1125,
  `installer/playbooks/60-register.yml`, `installer/inventory/example/hosts.yml`,
  `installer/tests/test_registration.py`, `installer/tests/test_sandbox_mirror.py`,
  `installer/tests/test_services_argocd.py`, `docs/cloud-integration.md`, `docs/install.md`, `docs/onboarding.md`).
  Stopping one server can change the vnet gateway's MAC and interrupt the
  other servers' outbound traffic for about 45 seconds. Stage 60 persists `net.ipv4.conf.all.arp_notify=1` and verifies
  it on every Proxmox node. Install and upgrade on a `simple` site need root SSH to every node in the `pve` inventory
  group. The operator docs give the manual workaround and the limits of the lab result.
