### Upgrade notes

- **The customer realm gets the product's sign-in flows and four settings** (#768). With `auth.sso.enabled`, the
  realm job of the chart, the Docker Compose install and the installer applies them at this upgrade, on every site:
  the flows `proxcloud first login` and `proxcloud post login`; first and last name optional; username editing off
  and the **Update Email** required action disabled (Keycloak 26.8.2's defaults: only a value changed by hand is set
  back); `view-realm` for the `proxcloud-idp-admin` service account; `manage-account-links` taken out of the account
  role `manage-account`. No identity provider is changed and no flow is deleted
  (`IMPORT_MANAGED_AUTHENTICATION_FLOW=no-delete`, new): a provider added for everybody keeps its flows until you
  select the new ones on it (self-hosting docs, Single Sign-On, "Adding one"). Keycloak's account console keeps
  **Linked accounts**: in Keycloak 26.8 `manage-account` alone allows a link there. With
  `keycloakConfigCli.enabled: false`, apply `files/keycloak-sso.json` yourself.

### Security

- **Sign-in through a provider for everybody: no silent link, and the account's one-time code is asked** (#768,
  `deploy/charts/proxcloud/files/keycloak-sso.json`, `templates/keycloak/config-cli.yaml`,
  `deploy/compose/compose.yaml`, `deploy/compose/keycloak-config/clients.json`, `docker-compose.yml`).
  `proxcloud first login` creates an account for a new address, and links an address that already has an account
  only after a sign-in to that account with a method it has, its one-time code included. It has no automatic link,
  no link by mail and no profile page; a provider that sends no address ends on an error page, with no account.
  `proxcloud post login` asks for the account's one-time code after every sign-in through the provider, which
  Keycloak's stock setup skips. The two settings that keep a person from changing the address of their account in
  Keycloak are pinned, and a provider that sends no name shows no Keycloak page. The realm file sets no mail server and names no provider; the
  password grant stays off. Checked by `deploy/tests/test_compose_production.py` (realm render). The same realm
  file was imported and its flows run on Keycloak 26.8.2 with keycloak-config-cli 6.5.1-26.5.5 on a lab.
