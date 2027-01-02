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

### Without a stored key

If your operator enables workload identity, open **Organization → Members → Service accounts**, select **Tokens** for a Read or Manage account, then open **Workloads → Add workload**.
Copy the pod or GitHub workflow example from **Show setup**; it contains no secrets. Select **Refresh** to check the last use or refusal. Removing a workload ends its ProxCloud tokens immediately.

#### Kubernetes

**Whoever may create pods in that namespace can become the account.** Use a namespace of its own for the job and an account with the lowest level it needs.

Kubernetes gives the pod a token of its own, made for this one workload. The pod exchanges it for a project token that lasts one hour. This pod uses the Kubernetes service account `web` in the namespace `shop`. Replace both addresses and the project ID, and copy the audience from **Show setup** into both places. The pod must be able to reach the API address over HTTPS:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: count-resources
  namespace: shop
spec:
  serviceAccountName: web
  automountServiceAccountToken: false
  restartPolicy: Never
  containers:
    - name: job
      image: python:3.14-bookworm
      command: ["/bin/sh", "-ec"]
      args:
        - |
          answer=$(curl --fail --silent --show-error https://api.example.com/api/v1/iam/token \
            --data-urlencode grant_type=urn:ietf:params:oauth:grant-type:token-exchange \
            --data-urlencode subject_token_type=urn:ietf:params:oauth:token-type:jwt \
            --data-urlencode subject_token@/var/run/proxcloud/token \
            --data-urlencode audience=proxcloud-wi_0123456789abcdef01234567)
          token=$(printf %s "$answer" | python3 -c 'import json, sys; print(json.load(sys.stdin)["access_token"])')
          curl --fail --silent --show-error -H "Authorization: Bearer $token" \
            https://api.example.com/api/v1/project/PROJECT_ID/resources/counts
      volumeMounts:
        - name: proxcloud
          mountPath: /var/run/proxcloud
          readOnly: true
  volumes:
    - name: proxcloud
      projected:
        sources:
          - serviceAccountToken:
              audience: proxcloud-wi_0123456789abcdef01234567
              expirationSeconds: 600
              path: token
```

Use the project token until it is nearly over, then exchange again: Kubernetes renews the file by itself.

#### GitHub Actions

Choose **GitHub Actions** when adding a workload. Enter the repository as `owner/name` and the exact branch (default `main`).
**Anyone who can push to that branch can become the account.** Protect the branch and use a service account with the lowest level the workflow needs. ProxCloud accepts `push`, `workflow_dispatch`, and `schedule` on that branch, not tags or pull requests. The first successful exchange binds the rule to the repository's ID, so a replacement repository with the same name will not inherit access.

Save this example as `.github/workflows/count-resources.yml` on that branch. Replace the branch if needed, use the token URL and audience from **Show setup**, and replace `PROJECT_ID`. The runner must be able to reach the API over HTTPS. No GitHub repository secrets are needed.

```yaml
name: Count ProxCloud resources
on:
  push:
    branches: [main]
  workflow_dispatch:
jobs:
  count:
    runs-on: ubuntu-latest
    permissions:
      id-token: write
    env:
      AUDIENCE: proxcloud-wi_0123456789abcdef01234567
      TOKEN_URL: https://api.example.com/api/v1/iam/token
      COUNTS_URL: https://api.example.com/api/v1/project/PROJECT_ID/resources/counts
    steps:
      - name: Exchange identity and count resources
        shell: bash
        run: |
          set +x
          proof=$(printf 'Authorization: Bearer %s\n' "$ACTIONS_ID_TOKEN_REQUEST_TOKEN" |
            curl --fail --silent --show-error --header @- \
              "$ACTIONS_ID_TOKEN_REQUEST_URL&audience=$AUDIENCE" | jq -er '.value')
          response=$(printf '%s' "$proof" |
            curl --fail --silent --show-error "$TOKEN_URL" \
              --data-urlencode grant_type=urn:ietf:params:oauth:grant-type:token-exchange \
              --data-urlencode subject_token_type=urn:ietf:params:oauth:token-type:jwt \
              --data-urlencode subject_token@- \
              --data-urlencode "audience=$AUDIENCE")
          token=$(printf '%s' "$response" | jq -er '.access_token')
          printf '::add-mask::%s\n' "$token"
          printf 'Authorization: Bearer %s\n' "$token" |
            curl --fail --silent --show-error --header @- "$COUNTS_URL"
```

The project token lasts one hour. The GitHub identity token is also a credential and can be exchanged again until it expires. Do not put either token in logs or artifacts.

If an exchange answers `400`, look at **Last refusal** beside the workload. `503` means verification is temporarily unavailable, for example because the cluster did not answer or ProxCloud could not fetch a needed GitHub signing key. Try again. Moving the project to another organization removes its workload rules.

## When a member leaves

The member's own project access tokens, sandbox API keys and registry tokens end when you remove them from the project or the organization. They do not work again when the member comes back. Credentials the member issued for a service account, and workloads they added to one, belong to the project and go on.

When you remove a member from a project or organization, the dialog checks the service accounts you can manage. It links to accounts where the member issued credentials that still work or added a workload. An account that is switched off is marked as off: its workloads get no tokens now, but work again when somebody switches it on. Check **Created by** for project access tokens and under **Workloads**. Use the project API to check `madeBy` for registry logins and sandbox keys. Replace or revoke those credentials separately. Remove a workload that the member can still use, for example through a repository they can push to: that ends its tokens at once, while replacing the account's tokens does not stop it. If the check fails, you can still remove the member and review tokens afterward.

## Replace or revoke a token

**Expires soon** means seven days or less remain. To avoid a gap, create a replacement, switch the job to it and check **Last used** after a successful request. The time updates at most once a minute. Match the old token by its name and hint, select **Revoke** and confirm.

Revocation stops the next request, not work already in progress. **S3 keys and cluster logins can keep working after a token expires or is revoked.** Rotate those credentials separately if needed.

If your operator disables new tokens, existing tokens keep working until they expire or you revoke them. You can still list and revoke them here.
