### Added

- Single sign-on: groundwork for guests of an organization's Microsoft Entra tenant. The API can read from an access token which tenant and object Microsoft named, the guest's home tenant, and whether the address belongs to that tenant. No setting turns this on yet, so sign-ins and tokens stay as they are.

### Fixed

- Single sign-on: saving a provider fails when Keycloak answers that the provider or one of its claim mappers does not exist. Before, the save counted as done, also without the mapper that reads the groups.

### Upgrade notes

- The Keycloak realm job adds five user attributes, `entra_tid`, `entra_oid`, `entra_idp`, `entra_email` and `entra_edov`, which only an administrator can see and edit, and five mappers of the same names to the client scope `proxcloud-sso`. If you run Keycloak without the job, apply `files/keycloak-sso.json` of the chart again.
