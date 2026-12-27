# Project access tokens

Use a project token for a script or MCP client that needs just one project. Sign in, select the project and open **Organization → Members → Access tokens**. You see only the tokens you made for this project. Personal tokens stay in your account settings.

## Choose the least access the job needs

- **Read** can list and inspect cloud resources but cannot get credentials or call actions, even actions that list data.
- **Manage** can also change or delete resources and get cluster logins (kubeconfig), but cannot read S3 keys.
- **Full** can also read S3 keys and connect DNS zones, but cannot manage the project itself.

No level gives access to your account, your organization, other projects, members or billing. A token cannot make another token. Your current permissions and your organization’s sign-in rules still apply.

## Create and use a token

1. Choose **New access token**. Name it after the job, then choose a level you hold.
2. Choose **30 days**, **90 days** or **Choose a date**. A date ends at 23:59:59 UTC. If the site allows less time, the message tells you the limit. Pick an earlier date and try again.
3. Select **Create token**. Copy the token into your secret store before closing the dialog. You cannot display it again.
4. Have your secret store set `PROJECT_TOKEN` in the job’s environment. The dialog shows a curl command to count resources and an MCP configuration for clients that expand environment variables. Both send the token as a bearer, not in the URL.

For MCP, give the tool the project ID. A project token cannot list your projects. A tool appearing in the list does not mean the token can run it.

## Replace or revoke a token

**Expires soon** means seven days or less remain. To avoid a gap, create a replacement, switch the job to it and check **Last used** after a successful request. The time updates at most once a minute. Match the old token by its name and hint, select **Revoke** and confirm.

Revocation stops the next request, not work already in progress. **S3 keys and cluster logins can keep working after a token expires or is revoked.** Rotate those credentials separately if needed.

If your operator disables new tokens, existing tokens keep working until they expire or you revoke them. You can still list and revoke them here.
