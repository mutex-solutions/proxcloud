# Users

Manage platform user accounts. Base path: `/admin-api/v1/users`.

## The user object

| Field | Type | Description |
|---|---|---|
| `id` | string | User id. |
| `sub` | string | Primary subject identifier. |
| `first_name` | string | First name (omitted when empty). |
| `last_name` | string | Last name (omitted when empty). |
| `email` | string | Email address. |
| `identities` | array | Linked identities, always present. Each entry has `sub` and `issuer`. |

## GET /admin-api/v1/users

Lists users, paginated.

| Parameter | Type | Required | Description |
|---|---|---|---|
| `email` | string | no | Exact email match, in any letter case. A value of only white space, or longer than 255 bytes, matches no user. |
| `sub` | string | no | Matches the primary `sub` or any linked identity's `sub`. |
| `limit` | integer | no | Page size (default 50, max 500). |
| `marker` | string | no | Keyset cursor from the previous page's `next_marker`. |

```bash
curl --aws-sigv4 "aws:amz:us-east-1:execute-api" \
  --user "pk<access-key-id>:sk<secret-key>" \
  "https://<host>/admin-api/v1/users?email=jane@example.com"
```

Response `200`:

```json
{
  "data": [
    {
      "id": "665f1c2ab8d34a0012345678",
      "sub": "user-9c4d1a2b3e4f5a6b7c8d9e0f1a2b3c4d",
      "first_name": "Jane",
      "last_name": "Doe",
      "email": "jane@example.com",
      "identities": [
        { "sub": "user-9c4d1a2b3e4f5a6b7c8d9e0f1a2b3c4d", "issuer": "api" }
      ]
    }
  ]
}
```

## GET /admin-api/v1/users/{id}

Fetches one user.

Response `200`: `{ "data": { ...user } }` — same shape as above.

Errors: `404 NOT_FOUND` when the id doesn't exist.

## POST /admin-api/v1/users

Creates a user. Without `sub` the login account is made in Keycloak and the response carries a `temporary_password`, once; a platform with no identity service account answers `400`. With `sub`, for an integrator who manages the identity provider, it pre-creates the row their first login under that subject lands on.

| Field | Type | Required | Description |
|---|---|---|---|
| `email` | string | yes | The user's email address, stored in lower case: one bare address, no display name, at most 255 bytes. Must not already exist, in any letter case. |
| `sub` | string | no | Subject identifier at your identity provider. |
| `first_name`, `last_name` | string | no | Name on the account. |

Response `200` to a create with `"sub": "idp-jane-0001"`:

```json
{
  "data": {
    "id": "665f1c2ab8d34a0012345678",
    "sub": "idp-jane-0001",
    "email": "jane@example.com",
    "identities": [
      { "sub": "idp-jane-0001", "issuer": "api" }
    ]
  }
}
```

Without `sub`, `sub` is the id of the login made at the identity provider, `identities` is `[]` until that login signs
in, and the response adds `temporary_password`.

Errors:

| Status | Condition |
|---|---|
| `400 BAD_REQUEST` | Malformed body. |
| `400 BAD_REQUEST` | `email is not a valid address`: not one bare address, or longer than 255 bytes. Nothing is stored and no login is made. |
| `409 CONFLICT` | `A user with this email already exists.` |

## DELETE /admin-api/v1/users/{id}

Deletes a user: their login in the identity provider first, then, in one database transaction, their memberships of
every organization and project, their personal API keys, project tokens, sandbox keys and registry tokens, and the user
itself, so a user created later with the same `sub` starts with nothing. A session token that has not expired yet is
refused. Service accounts belong to their project and stay. A
refusal changes nothing, except when the user became an organization's only owner while the delete ran: then the login
is already gone; give the organization another owner and send the delete again. The login cannot be put back, so after a
`400` or a `502` it may already be gone while the rest stays: send the delete again, and it finishes. Until then the
user cannot sign in, and none of their keys work.

A deleted `sub` cannot sign in again until you create a user with it (`POST /admin-api/v1/users` with `sub`).

Response `200` with an empty body.

Errors:

| Status | Condition |
|---|---|
| `400 BAD_REQUEST` | `The user could not be deleted. Send the request again.`: the database part failed. |
| `404 NOT_FOUND` | The id doesn't exist. |
| `409 CONFLICT` | `Cannot remove the last owner`: the user is the only owner of an organization. `GET /admin-api/v1/organizations?member_sub=<sub>` lists the user's organizations, each with its `members` and their `role`: the one where the user is the only `OWNER` blocks the delete. Give it another owner (`POST /admin-api/v1/organizations/{id}/members`, or `PUT …/members/{sub}/role`), or delete it in the operator console once it has no projects, then delete the user. |
| `502 BAD_GATEWAY` | The identity provider did not remove the login. |
