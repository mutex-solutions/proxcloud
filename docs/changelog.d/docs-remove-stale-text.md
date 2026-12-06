### Fixed

- **The docs pages of both consoles no longer carry text from older designs or text the code contradicts** (#742,
  `web/client/src/docs/content/`, `web/admin/src/docs/content/`; text only). Removed: the RabbitMQ and broker
  migration notes (no release ran a broker), the notes about charts not published yet, the notes of the screenshot
  run, and "not verified on a lab" where a later release verified it. Corrected: the upgrade command of v0.14.1 (the
  chart refuses an upgrade without the `jobsMigration` values), the savings plan discount (none below the commitment,
  and no minimum charge), activation and the first sign-in (no default project), the key of a user (`sub`, not the
  email), the console's labels (Connect, Console, Add to project, Certificates, Functions, Account settings), the API
  image's runtime (Alpine), the bundled Keycloak version, what a platform upgrade moves (cert-manager too) and the
  VLAN tag of the platform network.
