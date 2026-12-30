# Register an existing GitHub App

An operator with `admin:integration:manage` can save one GitHub.com App for
each purpose. Registration does **not** enable builds or coding tasks, connect
any projects or start a platform run. It is separate from the `GitHub` token
used for template packages.

Use different Apps. The `builds` App needs **Contents: read**. The `agents`
App needs **Contents: write** and **Pull requests: write**. Both may have the
automatic **Metadata: read** permission. Do not grant any other permissions.

Send `POST /api/v1/admin/integrations` using the existing operator API.
The example shows placeholders, not usable credentials. Send the request
over HTTPS and keep the body out of command history and logs.

```json
{
  "thirdParty": "GitHubApp",
  "config": {
    "purpose": "builds",
    "appId": 12345,
    "clientId": "your-client-id",
    "slug": "your-builds-app"
  },
  "secret": {
    "clientSecret": "replace-with-client-secret",
    "privateKey": "replace-with-PEM-encoded-RSA-private-key"
  }
}
```

The portal signs an App JWT and checks the App identity and permissions with
GitHub. This checks the private key, **not** the OAuth client secret. If the
site has no encryption key, registration fails. Both credentials are
write-only. `GET /api/v1/admin/integrations/type/GitHubApp` returns the public
configuration and integration IDs to operators with `admin:integration:read`.

To rotate credentials, send the full body, including both secrets, to
`PUT /api/v1/admin/integrations/{id}`. The purpose cannot change. A duplicate
registration or a concurrent replacement returns 409; reload before deciding
whether to retry. `DELETE /api/v1/admin/integrations/{id}` removes the local
registration, not the GitHub App or its installations on GitHub.
