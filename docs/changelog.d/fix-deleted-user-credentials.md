### Fixed

- Deleting a user now ends everything that acts as them: personal API keys, project tokens, sandbox keys and registry tokens are deleted with the user, and a session token that has not expired is refused. Before, these kept working after the delete, and using one could bring the user back. Service accounts and resources belong to their project and stay. If a delete stops halfway, nothing acts as the user, and deleting again finishes it.
- Operators can end all keys and tokens of a user who stays: **End all keys** on the user's page, or `DELETE /api/v1/admin/user/{id}/credentials`. Disabling an account or resetting its password in the identity provider does not end them. See [When a person is deleted, removed or disabled](../auth.md#when-a-person-is-deleted-removed-or-disabled).

### Upgrade notes

- **Keys of users deleted earlier end with the upgrade.** The API deletes them at its first start and logs how many. If a job still uses the key of a deleted user, give it a [project service account](../api.md#project-service-accounts) before you upgrade.
- **A deleted user stays deleted.** If you manage logins in your own identity provider, someone you deleted here no longer comes back at their next sign-in. Create the user again with the same `sub` through the Admin API.
- **Look through the user list once after the upgrade.** Someone you deleted before it, who used the portal again right after the delete, is back in the list and keeps the keys made since then. Delete them again.
