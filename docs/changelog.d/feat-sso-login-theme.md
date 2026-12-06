### Upgrade notes

- **The bundled Keycloak gets the `proxcloud` login theme.** With the chart's Keycloak (`keycloakx.enabled`), the
  Docker Compose install and the installer, the realm job sets the login theme of the realms it writes to `proxcloud`
  when it applies a changed realm file: at install, at this upgrade (the theme is new in the file) and at a later
  upgrade that changes the file. keycloak-config-cli skips a realm file it has already imported unchanged, so a login
  theme chosen there by hand is replaced at this upgrade and then stays until the realm file changes again. An
  external Keycloak is not touched; to use the theme there, copy
  `deploy/charts/proxcloud/files/keycloak-theme/proxcloud` to `/opt/keycloak/themes/` and choose it. The chart now
  sets `keycloakx.extraVolumes` and `extraVolumeMounts`, and the two go together: an install's own value replaces
  the chart's whole. Own `extraVolumes` without own
  `extraVolumeMounts` leaves the chart's mount without its volume, and Kubernetes refuses the upgraded StatefulSet
  (`volumeMounts[0].name: Not found: "proxcloud-theme"`): set both. Without the theme's entries from the chart's
  `values.yaml` in them, Keycloak falls back to its own look. A theme of your own mounted at
  `/opt/keycloak/themes/proxcloud` (admin docs, Login branding) takes their place instead, not a place beside them:
  Kubernetes refuses two mounts on one path.

### Added

- **Sign-in: Keycloak's remaining pages in the console's look** (#735, `deploy/charts/proxcloud/files/keycloak-theme/`,
  `templates/keycloak/theme-configmap.yaml`, `templates/keycloak/config-cli.yaml`, `values.yaml`,
  `deploy/compose/compose.yaml`, `deploy/compose/keycloak-config/`, `web/client/e2e-keycloak/`). The password,
  one-time code, "this address already has an account", error and expired pages use a `proxcloud` theme: Keycloak's
  `keycloak.v2` pages with one stylesheet, the logo and the title, in the light and dark schemes. No page template is
  copied, so a Keycloak upgrade brings its pages, and the fixes in them, unchanged. `npm run test:keycloak-theme` in
  `web/client` checks the five pages on Keycloak 26.8.2 and keeps their screenshots.
