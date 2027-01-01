## 2026-12-31: One-click app installation runner

The API advances each app install in a leased PostgreSQL job. The app lock serializes installation with deletion, project suspension and certificate delivery. The runner captures server identity from the create row and checks it against Proxmox before touching a VM. It configures the firewall before installation, opens inbound ports only after health checks pass, and applies customer DNS last. Checkpoints keep the app row and sealed instance data in sync across restarts.
