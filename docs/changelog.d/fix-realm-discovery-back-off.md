### Fixed

- **After a restart the API finds a realm within seconds of the identity provider answering** (#711,
  `internal/oidc/oidc.go`, `cmd/api/main.go`, `deploy/compose/compose.yaml`). The API reads each realm's OIDC metadata
  and keys when it starts. Until it has them, a token of that realm is answered `401`: a console session, an MCP client
  that signed in through the identity provider. A realm that did not answer at the first try was asked again every 30
  seconds, so an API that started before Keycloak answered (both restarted together, a host reboot) refused these tokens
  for up to 30 seconds after Keycloak was ready. On `/mcp` that `401` is the same answer as for a request with no
  credential, so an MCP client that connected in that time started its sign-in flow again and waited. A customer's API
  key is not part of this: it is refused only until the first try has ended, found or not, before and after this change.
  A missing realm is now asked again after 1, 2 and 4 seconds, then every 4 seconds for two minutes, then after 8 and 16
  seconds and every 30 seconds as before; each wait is up to a fifth shorter, so that replicas do not ask together. A
  realm found starts the short waits again for the ones still missing (a first install, where the customer realm is
  imported after Keycloak is up) and is not asked again itself. That is 40 to 50 tries in the first five minutes for a
  realm that is not there, where it was 10, and one every 24 to 30 seconds after that, where it was one every 30. No
  answer of the API changes, only for how long the `401` is given. The log has one `oidc issuer discovery failed` line
  per realm and cause, where it had one per try, and one `oidc realm discovered` line per realm. Compose: the API
  container now starts when Keycloak answers its health check, where it started as soon as Keycloak's container had.
  `proxcloud-up.sh` already waits for that before it starts the API, on an install and on an upgrade, so nothing changes
  there; a plain `docker compose up -d` on a stopped stack now waits for it too, and ends with an error and leaves a new
  API container not started while Keycloak is unhealthy (a running API container is left as it is). Docker does not
  order the restart after a host reboot, and Kubernetes orders nothing: there the short waits do it. Checked with a fake
  identity provider on a simulated clock (`internal/oidc/oidc_test.go`: found at most 4 seconds after it answers, for a
  provider that takes 0 to 115 seconds; the count of tries in five minutes; the 30 seconds after the first two minutes)
  and in `deploy/tests/test_compose_production.py`. The order of Compose was measured in a throwaway project of two
  containers on a workstation (Docker 29.10.1, Compose 5.8.1), not with the product's stack. Not run against a real
  Keycloak or on a lab ([auth.md](docs/auth.md)).
