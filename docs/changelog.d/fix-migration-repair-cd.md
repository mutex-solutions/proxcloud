### Fixed

- Document how to download and verify the Linux migration repair CD. On Docker Compose, `--migration-iso-dir` keeps the optional read-only CD mount across installs and upgrades.
- If guest repair finds no network card configuration, it explains how to prepare a never-booted cloud image or import it as an image instead.
- On Docker Compose, a repeated `install` keeps the files that a site added to `COMPOSE_FILE` in `.env`. It dropped them before, and could remove the services they defined.
