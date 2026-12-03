### Upgrade notes

- **Operator realm: no password grant on `proxcloud-admin` and `proxcloud-admin-api`, and `seed-operator.py` takes an
  Admin API key** (#628, refs #593). Applied to the realms the chart or the Compose install derives at the next
  `helm upgrade` / `proxcloud-up.sh upgrade`. A script that took an operator token with `grant_type=password` gets
  `unauthorized_client`: sign its calls with an Admin API key (SigV4) instead, made under System → API keys or with
  `proxcloud-api admin-key create` in the API pod. `deploy/seed/seed-operator.py` now reads that key from
  `PROXCLOUD_ADMIN_KEY` (`{"id": "pk…", "secretKey": "sk…"}`, as the command prints it);
  `PROXCLOUD_TOKEN_URL`, `PROXCLOUD_ADMIN_USER`, `PROXCLOUD_ADMIN_PASSWORD` and `PROXCLOUD_ADMIN_CLIENT` are gone.
  The installer passes its own key. An external identity provider is not changed.

### Security

- **The operator realm takes no password grant** (#628, refs #593). `proxcloud-admin` and `proxcloud-admin-api` had
  `directAccessGrantsEnabled` on, so the operator's name and password were enough for a token that the operator
  console's routes, or the Admin API, accept, without the browser flow and so without what only that flow asks for
  (WebAuthn, an identity provider's sign-in). Both now have it off: `proxcloud-admin` signs in through the redirect
  only and `proxcloud-admin-api` has no flow on the derived realms. Brute force detection stays on. The seed and the
  installer sign with an Admin API key. Keycloak's own `admin-cli` still takes the password grant on its realm; its tokens
  carry `azp=admin-cli`, which the operator routes and the Admin API refuse.
