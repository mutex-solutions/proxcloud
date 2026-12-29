### Upgrade notes

- **Another identity provider means removing single sign-on and adding it again.** A saved provider of an organization
  keeps its protocol, metadata URL, client ID and issuer (SAML: entity ID). Existing providers and linked accounts keep
  working, and nothing restarts for them. After the new provider is added, people with an account sign in to it once
  before it is linked. If an organization changed one of these fields earlier and does not know why, remove the provider
  and add it again. The same goes for a provider that is missing from Keycloak at the time of the upgrade.

### Security

- **The server behind an organization's identity provider is fixed.** Accounts stay linked to a provider, so
  `PUT /api/v1/organizations/{id}/sso` answers `409` for another protocol, metadata URL or client ID, and when the
  metadata behind the same URL names another issuer. The client secret, a renewed certificate of the same issuer, roles,
  projects and domains can still be saved. Removing the provider ends its links, and the next one gets a new alias.
  A provider lost from Keycloak is made again only with the issuer it was saved with.

### Fixed

- **Two changes of one identity provider at the same time.** They run one after the other. A save that another change
  overtook answers `409` and changes nothing, and an operator's stop is no longer overwritten by a save in progress.
