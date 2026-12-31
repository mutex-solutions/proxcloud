# Register a GitHub App

An operator with `admin:integration:manage` can save one GitHub.com App for
each purpose. Registration does **not** enable builds or coding tasks, connect
any projects or start a platform run. It is separate from the `GitHub` token
used for template packages.

## Create a builds App without copying credentials

In **Managed services**, open the location's shared **Functions** settings.
Save the draft before leaving for GitHub, then under **GitHub Builds** choose
**Create GitHub App**. Confirm the name in GitHub and return in the same tab
within 15 minutes. If your console session ended meanwhile, sign in again in
that tab and the registration continues. The server validates the App and seals its credentials; the
console only shows public registration status. Set `PROXCLOUD_SELF_UI_BASE_URL`
and `PROXCLOUD_SELF_ADMIN_BASE_URL` to the respective HTTPS console origins.
Exclude the `/github/builds/callback` query string and its referrer from any
external proxy or ingress access logs.

Registration is shared across locations. It does not authorize any location
to run builds. Review the isolation warning, enable the project registry and
functions, explicitly consent, save the settings, and run Check and Apply at
that location. A failed Apply leaves the App registered: retry the platform
run without creating another App. Disabling builds leaves ordinary functions,
template RUN settings, and the App unchanged.

## Use an existing GitHub App

For builds, choose **Use an App I have** in the same panel to enter its public
identity, OAuth client secret and private key. The credentials are write-only.

Use different Apps. The `builds` App needs **Contents: read**. The `agents`
App needs **Contents: write** and **Pull requests: write**. The separate
[`runners` App](github-runners.md#connect-an-organization) needs only the organization
permission **Self-hosted runners: write**. All may have the automatic **Metadata:
read** permission. Do not grant any other permissions.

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

## Offer repository selection to a project (builds App only)

Set the App's user authorization callback to `https://<client-console>/github/callback`,
and request user authorization during installation. The console origin must agree
with the portal's configured UI base URL. On **every API replica**, set
`PROXCLOUD_GITHUB_BUILDS_LINK_PROJECTS` to the comma-separated exact project IDs
to offer linking to. Empty or unset offers it nowhere. This setting enables only
repository selection, not builds, branch polling, deploys or coding tasks. An
enabled API requires the configured secret-encryption key to be at least 32 bytes.

In **Functions**, install the App or connect an existing installation. GitHub
returns to the same tab. Tick the repositories this project may read and save.
Saving replaces the whole project's selection; an empty selection removes all
repositories. Cancelling, an incomplete list, or an expired callback does not
replace the previous selection. A new connection supersedes unfinished attempts
for that project. A grant reflects the person's GitHub rights **at connection
time**; remove the repository from the installation on GitHub to withdraw access.
Changing the builds App registration invalidates its old grants and pending flows.
When a saved grant is read, loss of the linker's portal manage permission discards
it. This is not a background revocation monitor.

If GitHub confirms that an installation is suspended or gone while the portal
polls a branch or prepares an attempt, only sources on that installation pause.
Its pending builds cannot deploy, even if a running worker reports a digest later.
Other installations and the currently serving deployment are unchanged. Connect
again after restoring access. A delayed suspension reply from before the new
connection does not revoke it. A network timeout alone does not revoke access.

| Customer-session endpoint (under `/api/v1`) | Input and result |
| --- | --- |
| `GET /project/{id}/github?purpose=builds` | Read permission. Returns only saved installations and selected repository metadata. |
| `POST /project/{id}/github/connect` | Manage permission. `{"purpose":"builds","installed":true}` returns an authorize URL; omit `installed` to start installation. |
| `POST /github/callback` | Manage permission on the signed state's project. `{code,state}` exchanges once and lists choices; `{state,repositoryIds}` saves once. No installation IDs, names or permissions from the browser. |

**Credential inventory:** The browser receives the signed state (at most 30 minutes)
and GitHub's single-use code. Callback parameters live in memory, not browser
storage. The database stores the state digest, never its bearer value or the code.
GitHub's user token stays inside the discovery call; the portal never stores it
or sends it to a client. The choice list is sealed, valid for at most ten minutes,
and bounded to one outstanding snapshot per project. An abandoned encrypted
snapshot may remain until another connection or project teardown. The final
selection is sealed separately. Neither path mints an installation token or uses
the template package PAT. Project API tokens, service accounts and personal API
tokens cannot run these routes. Keep query strings out of the console ingress's
access logs: the browser can strip them only **after** its initial callback request.

## Preview: queue a function from a branch

**Everybody who can push to this branch can change what this function runs,
and that code can read the function's secrets.** Choose a protected branch.
Only the latest observed head is queued, not every push. No site has been
qualified to run builds by this change. Leave it off on serving sites: a new
function with only a source has no serving deployment until a build succeeds.

`PROXCLOUD_GITHUB_BUILD_PROJECTS` is a second, empty-by-default list of exact
project IDs. Every ID must also be in `PROXCLOUD_GITHUB_BUILDS_LINK_PROJECTS`.
Set both consistently on all replicas. Only the second option enables polling.
The scheduler uses a short-lived, single-repository, read-only installation
token; it does not save that token. Function settings and build history store
the selected repository name, branch, paths and commit, not the full grant.

In a customer session, use `source` instead of `image` on a function create,
or PATCH it onto a function already serving an image. `linkId` is the selected
installation's decimal ID as a string, and `repositoryId` must belong to it.
Stop following any image tag first. For example:

```json
{"source":{"linkId":"42","repositoryId":123,"branch":"main","rootDir":"","dockerfile":"Dockerfile","autoDeploy":true}}
```

The first poll is requested immediately; later polls run about every 30 seconds
with backoff. Omit `autoDeploy` or set it false to request only the first head.
`GET /api/v1/project/{id}/functions/{fn}/builds` returns up to 20 recent records.
`POST` there resumes a rollback-paused source and requests a fresh poll, even
for the same commit. A manager can send `source: null` to disconnect, keeping
the current image. Before a first image exists, supply an image in that PATCH
or delete the function. Edits to settings alone do not queue a build.

## Worker contract (off by default)

Without a separately registered, qualified executor the queue does not start
pods. The scheduler reserves at most one open attempt per function, two per
project and the configured site limit. A project can start 20 attempts per
rolling hour, including retries and attempts of deleted functions. Each build
has up to three attempts. An attempt is metered like a sandbox (1 CPU, 2 GiB
RAM, 10 GiB disk) only from observed container start. Superseded work still
counts. Leave the scheduler and observer installed when disabling starts.
Switching builds off for the site stops active attempts and blocks rollout
claims. A failed check of that setting defers new work without treating a
temporary read error as a request to stop an existing attempt.

### What a build costs

The site’s **sandbox minute** rates apply to each attempt separately. At the
seed rates, one minute costs 1 × USD 0.00142 for CPU plus 2 × USD 0.00018
for memory, or **USD 0.00178**. There is no free-minute allowance. The
operator can set the rate to zero. The 10 GiB scratch disk is a limit, not
an extra charge. Pushed images use the project's existing registry quota.

The worker starts the clock at the first observed container start, not while
the pod waits for a machine. It rounds the attempt's duration up to whole
minutes, at most 30. A failed or superseded attempt that ran for 10 seconds
costs one minute. A retry that runs for 61 seconds costs two more. A pod
that disappears is charged only through the last verified running time.
An attempt with no evidence of a start costs nothing. A later read of the
same attempt adds only newly confirmed minutes, never another startup fee.

The executor receives a short-lived GitHub archive URL for the frozen commit
and a separate push login for one attempt tag. Neither belongs in build logs.
The project manager should also avoid printing sensitive data during builds:
automatic log redaction cannot recognize every secret. Project readers can
retrieve archived output from `GET /api/v1/project/{id}/functions/{fn}/builds/{build}/log`.
The worker records log loss if capture cannot complete within ten minutes.
Each rollout uses the push digest in the project's own registry, not a tag.
A busy rollout or a suspended function holds a built image for a later pass.

### Executor qualification (not an activation procedure)

`PROXCLOUD_GITHUB_BUILD_EXECUTOR` defaults to false. The observer remains
registered when starts are off. The queue and linking switches do not imply
permission to dispatch. Even with all process switches on, the dispatcher
requires separate site consent, shared placement, managed functions and a
paired registry, current provider and firewall configuration, sandbox node
capacity, and a function-specific network probe for the current platform run
and BOM. The template worker's readiness bit does not qualify a function build.
Before each start the portal also compares the live egress policy and verifies
that dry-run pod creation without gVisor is denied by the named admission rule.

**No probe producer or published fetch-helper pin ships with this slice.** Do
not fabricate a probe receipt. Qualifying a site requires a separately approved
platform run and measured isolation, resource, registry and cleanup tests.
On a qualified shared site gVisor is the one wall between a customer's
Dockerfile and a node of the platform cluster.

The fetch helper rejects links (even internal symlinks), special archive entries,
multiple top-level directories, over 100,000 entries and more than 1 GiB of
compressed or expanded archive data. Only fetch receives the archive URL;
only the trusted push stage gets the attempt login. Kaniko is pinned separately
at the repository's known v1.29.4 digest. Its explicit confinement switches are
the upstream [v1.29.4 feature flags](https://github.com/osscontainertools/kaniko/blob/v1.29.4/pkg/config/featureflags.go).
The default public-base mirror is `mirror.gcr.io`, which can see the requested
image names; an explicit empty list disables mirroring.
