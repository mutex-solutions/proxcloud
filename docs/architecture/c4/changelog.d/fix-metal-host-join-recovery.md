## 2026-12-31: Recover an interrupted server join

The installer records completed join cleanup before reporting a stop. An interrupted join can revoke its temporary SSH key through another quorate member only if live membership confirms the original member is gone. A timeout on the joining node does not skip key revocation or the check for an active admission process on the original member. After a failed join settles, the installer checks membership and QDevice status; it does not restore quorum configuration automatically.
