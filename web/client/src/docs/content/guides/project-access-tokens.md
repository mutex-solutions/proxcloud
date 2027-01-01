# Project access tokens

Use a project token for a script or MCP client that needs just one project. Sign in, select the project and open **Organization → Members → Access tokens**. You see only the tokens you made for this project. Personal tokens stay in your account settings.

## Choose the least access the job needs

- **Metrics** can only read the project’s [metrics for Prometheus](/docs/guides/project-metrics). You see it when your operator has switched project metrics on. Only a token can have this level, not a service account.
- **Read** can list and inspect cloud resources but cannot get credentials or call actions, even actions that list data.
- **Manage** can also change or delete resources and get cluster logins (kubeconfig), but cannot read S3 keys.
- **Full** can also read S3 keys and connect DNS zones, but cannot manage the project itself.

No level gives access to your account, your organization, other projects, members or billing. A token cannot make another token. Tokens you create under **Access tokens** follow your current permissions and your organization’s sign-in rules.

## Create and use a token

1. Choose **New access token**. Name it after the job, then choose a level you hold.
2. Choose **30 days**, **90 days** or **Choose a date**. A date ends at 23:59:59 UTC. If the site allows less time, the message tells you the limit. Pick an earlier date and try again.
3. Select **Create token**. Copy the token into your secret store before closing the dialog. You cannot display it again.
   You can have 50 valid tokens in a project. Revoke one you no longer use to make room.
4. Have your secret store set `PROJECT_TOKEN` in the job’s environment. The dialog shows a curl command to count resources and an MCP configuration for clients that expand environment variables. Both send the token as a bearer, not in the URL.
   A token of the level **Metrics** cannot use them: the dialog shows a [Prometheus job](/docs/guides/project-metrics#add-the-job-to-prometheus) instead.

For MCP, give the tool the project ID. A project token cannot list your projects. A tool appearing in the list does not mean the token can run it.

## Run a job as a service account

A service account belongs to one project. **It keeps working when its creator or the person who made a token leaves.** It cannot sign in to the console. Your organization’s sign-in rules do not apply to it.

1. Open **Organization → Members → Service accounts**. You need `iam:manage` in this project. Organization owners, organization admins and project owners have it.
2. Select **New service account**, enter a name and choose the lowest level the job needs. Select **Create account**. This does not issue a token.
3. Find the account and select **Tokens → New access token**. Choose a level both you and the account hold, set the expiry and copy the token as above. The secret appears only once.
4. To stop one job, select **Revoke** beside its token. To stop every job using the account, open the account’s actions menu and select **Switch off**. This revokes the account’s credentials. **Switch on** does not restore them. Issue new credentials before restarting jobs.

Moving a project to another organization switches off its service accounts. Review them before switching them back on. **Delete** removes the account and revokes its credentials.

Use the project API, not the **Tokens** dialog, to manage registry logins and sandbox API keys owned by the account. They stop working when the account is switched off or deleted, or when its project is moved or deleted. A registry pass already issued may last up to five minutes.

## When a member leaves

The member's own project access tokens, sandbox API keys and registry tokens end when you remove them from the project or the organization. They do not work again when the member comes back. Credentials the member issued for a service account belong to the project and go on.

When you remove a member from a project or organization, the dialog checks the service accounts you can manage. It links to accounts where the member issued credentials that still work. Check **Created by** for project access tokens. Use the project API to check `madeBy` for registry logins and sandbox keys. Replace or revoke those credentials separately. If the check fails, you can still remove the member and review tokens afterward.

## Replace or revoke a token

**Expires soon** means seven days or less remain. To avoid a gap, create a replacement, switch the job to it and check **Last used** after a successful request. The time updates at most once a minute. Match the old token by its name and hint, select **Revoke** and confirm.

Revocation stops the next request, not work already in progress. **S3 keys and cluster logins can keep working after a token expires or is revoked.** Rotate those credentials separately if needed.

If your operator disables new tokens, existing tokens keep working until they expire or you revoke them. You can still list and revoke them here.
