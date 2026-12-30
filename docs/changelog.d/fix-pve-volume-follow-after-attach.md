### Fixed

- When a request ends during a Proxmox attach to another server, the portal still checks where the disk landed so its
  volume row can follow it. An unnamed VM whose cluster listing and configuration disagree no longer makes every
  attach or retype in its project wait for the listing to catch up (refs #721, #694).
