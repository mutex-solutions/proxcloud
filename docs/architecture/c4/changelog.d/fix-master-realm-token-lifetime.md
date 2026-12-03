## 2026-12-03: the operator realm `master` keeps one-minute access tokens (#622, refs #580, no new element)

**What changed:** no container, component or relation. The keycloak-config-cli import the chart derives
(`deploy/charts/proxcloud/templates/keycloak/config-cli.yaml`) sets `accessTokenLifespan` to 60 s on the realm
`master` and 300 s on the other derived realms; it was 300 s on all of them. The Compose install's copy,
`deploy/compose/keycloak-config/master.json`, is regenerated from it.

**Why:** #580 set 300 s everywhere to cap a stolen access token at five minutes, but Keycloak's default on `master`
is 60 s, so the operator's tokens, the Keycloak admin console's and `admin-cli`'s included, lived five times longer.
The import sets 60 s rather than leaving the field out, since keycloak-config-cli keeps a value its import does not
name and a site on 0.13.0-rc.2 would keep 300 s.

**Diagrams updated:** none; the Keycloak row of `c2-containers.md` stays as it is.
