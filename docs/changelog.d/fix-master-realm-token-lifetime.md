### Security

- **The operator realm `master` keeps one-minute access tokens** (#622, refs #580,
  `deploy/charts/proxcloud/templates/keycloak/config-cli.yaml`). #580 set `accessTokenLifespan` to 300 s on every
  realm the chart or the Compose install derives, to cap a stolen access token at five minutes. On `master`, whose
  Keycloak default is 60 s, that made the operator's tokens live five times longer, the tokens of the Keycloak admin
  console and `admin-cli` included. The import now sets 60 s on `master` and 300 s on the other realms, where 300 s
  is the Keycloak default already. It sets 60 s rather than leaving the field out, because keycloak-config-cli keeps
  a value its import does not name, so a site on 0.13.0-rc.2 would keep 300 s.
  `deploy/compose/keycloak-config/master.json` is regenerated. *Test.* `deploy/tests/test_compose_production.py`
  asserts 60 s on `master` and 300 s on `clients`; it fails on the file of 0.13.0-rc.2.
