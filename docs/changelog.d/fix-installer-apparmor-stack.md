### Fixed

- **Installer on Ubuntu 26.04:** the portal's database no longer hangs while it is set up. On a management server with Ubuntu 26.04 and kernel 7.0.0-42 or later, the processes of one container could not signal each other, and PostgreSQL stopped at its first connection. Stage 30 now sets `kernel.apparmor_restrict_unprivileged_unconfined` to `0` before it installs k3s, as the Kubernetes node images do. Containers stay confined.
