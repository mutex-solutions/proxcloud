### Fixed

- **A server created with username `root` logs in over SSH the way the create chose** (#969). OpenSSH on every
  published image defaults to `PermitRootLogin prohibit-password`, so a password set on `root` was refused, while a key
  on `root` was wrapped by cloud-init's `disable_root` forced command. When the login user is `root`, the seed now
  writes `/etc/ssh/sshd_config.d/00-proxcloud-root-login.conf` with `PermitRootLogin yes` and reloads sshd, and sets
  `disable_root: false`, so both a password and a key work (`internal/cloud/pve/seed.go`). Root password login over
  SSH is exposed to brute force: the create form warns when the username is `root` and recommends a normal user (with
  `sudo`) or an SSH key (`web/client/src/pages/servers/CreateServerPage.tsx`, `docs/api.md`,
  `docs/cloud-integration.md`). The form hint no longer suggests `root` as the default account.
