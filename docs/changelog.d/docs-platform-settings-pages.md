### Fixed

- **Three operator docs pages now say what the product does** (#911, refs #892,
  `web/admin/src/docs/content/platform-admin/cloud/connect-a-cloud.md`,
  `web/admin/src/docs/content/platform-admin/settings/login-branding.md`,
  `web/admin/src/docs/content/platform-admin/cloud/template-updates.md`; text only). Connect a cloud said a new
  provider's traffic metrics start as `none`; a Proxmox provider meters from Proxmox's own counters (`pve`) from the
  start, as its *Usage metrics* section says. Login branding covered only the Helm chart; it now says how to change the
  theme on the one-host install: the theme directory Compose mounts from the checkout, a restart of the Keycloak
  container, and how to keep the theme across an upgrade. Template updates named only Ubuntu and Debian; it now names
  the CachyOS templates and the desktop editions too, and says that the lines it lists depend on the release. Not
  verified on a lab.
