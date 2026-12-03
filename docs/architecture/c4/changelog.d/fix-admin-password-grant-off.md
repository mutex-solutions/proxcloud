## 2026-12-03: the operator realm takes no password grant, the seed signs with an Admin API key (#628, refs #593)

**What changed:** a trust boundary, no container or component. The realms `keycloakConfigCli` derives (chart
`templates/keycloak/config-cli.yaml`) and the Compose realm generated from it (`deploy/compose/keycloak-config/master.json`)
set `directAccessGrantsEnabled` false on `proxcloud-admin` and on `proxcloud-admin-api`, which has no flow left on
them. `deploy/seed/seed-operator.py` signs its calls to `/api/v1/admin/**` with an Admin API key (SigV4, the signer
of `installer/library/proxcloud_api.py`) from `PROXCLOUD_ADMIN_KEY` instead of a password-grant token, and installer
stage 60 (`installer/playbooks/60-register.yml`) hands it the key it already mints.

**Why:** the seed was the only reason the operator client kept the password grant, and with it the operator's name
and password gave a token for the operator routes without the browser flow, so without WebAuthn or an identity
provider's sign-in. `proxcloud-admin-api` had the same grant as its only flow, and its tokens open the Admin API.
Keycloak's `admin-cli` keeps the grant; its `azp` is refused by both gates.

**Diagrams updated:** `c1-context.md` (the platform operator row) and `c2-containers.md` (the `/admin-api/v1/**`
row): the admin-api realm's bearer path needs a client with a flow, which the derived realms do not give.
