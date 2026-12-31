### Fixed

- **Uploads longer than a minute.** Traefik ended every request whose body took longer than 60 seconds to arrive, so a server disk, a bucket object or an ISO chunk sent from the browser failed on a slow line. The Compose file and the installer now allow 61 minutes, a little more than the hour the API allows for a server disk.
- **Uploads behind ingress-nginx.** The API's Ingress in the Helm chart no longer keeps the controller's limit of 1 MiB for a request, which answered `413` to ISO chunks, server disks and bucket objects. The API still enforces its own limits, and your own annotations win.
- **Compose upgrade with a closed umask.** On a host whose root has umask 077 or 027, `git checkout` of a release left files that the containers could not read, and `proxcloud-up.sh upgrade` stopped with `keycloak-config failed`. `upgrade` now repairs the modes as `install` did, and both also cover the login theme.
- **Variables of the shell.** `proxcloud-up.sh` no longer passes an exported `PLATFORM_SKIP_ROLLOUT_GATE`, `GITHUB_RUNNER_CONTROLLER`, `GITHUB_RUNNER_DIR`, `GITHUB_RUNNERS_LINK_PROJECTS` or `ACME_EMAIL` to Compose. Only `.env` sets them, as the help text says.
- **Rollout with an ISO staging volume.** With `api.isoStaging.existingClaim` on a volume that attaches to one node, an upgrade of the Helm chart could wait for ever, because the new API pod started on another node before the old one stopped. The old pod now stops first.

### Upgrade notes

- **Traefik restarts once.** With Compose the upgrade replaces the Traefik container, and `make upgrade` of the installer rolls out k3s's Traefik. Connections through it are cut once, also a running upload or console session.
- **A `HelmChartConfig` of your own.** If the site already has `kube-system/traefik`, the installer leaves it as it is and prints the two arguments to add for long uploads.
- **ISO staging in the Helm chart.** With `api.isoStaging.existingClaim` and `shared: false` the API is away during a rollout: for some seconds, or for as long as requests that run then need to end, 16 minutes at most. A volume that several nodes can mount takes `shared: true`; `api.strategy` also replaces the default.
- **Another proxy in front of the API** needs the same room for uploads: see the note at `api.ingress` in the chart's `values.yaml`.
