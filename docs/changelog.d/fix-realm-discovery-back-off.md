### Fixed

- **After a restart the API finds a realm within seconds of the identity provider answering** (#711,
  `internal/oidc/oidc.go`, `cmd/api/main.go`). The API reads each realm's OIDC metadata when it starts. Until it has
  it, a token of that realm is answered `401`: a console session, an MCP client that signed in through the identity
  provider. A realm that did not answer at the first try was asked again every 30 seconds, so an API that started before
  Keycloak answered (both restarted together, a host reboot) refused these tokens for up to 30 seconds after Keycloak
  was ready. On `/mcp` that `401` is the same answer as for a request with no credential, so an MCP client that
  connected in that time started its sign-in flow again and waited. A customer's API key is not part of this: it is
  refused only until the first try has ended, found or not, before and after this change. A missing realm is now asked
  again after 1, 2 and 4 seconds, then every 4 seconds for two minutes, then after 8 and 16 seconds and every 30 seconds
  as before; each wait is up to a fifth shorter, so that replicas do not ask together. A realm found starts the short
  waits again for the ones still missing (a first install, where the customer realm is imported after Keycloak is up)
  and is not asked again itself. That is 40 to 50 tries in the first five minutes for a realm that is not there, where
  it was 10, and one every 24 to 30 seconds after that, where it was one every 30. No answer of the API changes, only
  for how long the `401` is given. The log has one `oidc issuer discovery failed` line per realm and cause, where it had
  one per try, and one `oidc realm discovered` line per realm. Nothing orders the start: Compose starts the API as soon
  as Keycloak's container has started, as before (`proxcloud-up.sh` waits for Keycloak and its realms on an install and
  on an upgrade), Docker does not order the restart after a host reboot, and Kubernetes orders nothing; the short waits
  do it. Making the API container wait for a healthy Keycloak in `compose.yaml` was left out: with it, a plain
  `docker compose up -d` while Keycloak is unhealthy ends with an error and leaves every container it replaces not
  started, the API and any other service (measured in a throwaway project, Docker 29.10.1, Compose 5.8.1). Checked with
  a fake identity provider on a simulated clock (`internal/oidc/oidc_test.go`: found at most 4 seconds after it answers,
  for a provider that takes 0 to 115 seconds; the count of tries in five minutes; the 30 seconds after the first two
  minutes). Not run against a real Keycloak or on a lab ([auth.md](docs/auth.md)).
