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

For coding tasks, the `agents` App uses those permissions in two stages:

- **Read the base.** The sandbox fetches one repository with a short-lived
  **Contents: read** token. The portal uses read access to check that the
  person who connected the repository can still push and to verify the
  reviewed files against the task's original commit. If the base branch has
  advanced, the original commit remains the parent. If the branch is gone,
  publication stops.
- **Publish the reviewed change.** Only after the checks pass does the portal
  request a second token for that repository. **Contents: write** creates the
  Git objects and a new `proxcloud/<task>` branch. **Pull requests: write**
  opens a draft with maintainer edits disabled. The write token never goes
  to the sandbox. Do not grant **Workflows**; changes to workflow files are
  not published.

Retrying the same change can recover its branch and pull request, even if the
pull request has since closed. The portal never moves, force-pushes or deletes
an existing branch, reopens a pull request or merges it. If the GitHub plan
lacks drafts, the result is a link to compare the branches, not a regular
pull request.

In the admin console, open **System > Integrations**, choose **GitHubApp** under Repositories, pick the purpose and enter
the App's identity, client secret and private key. To replace credentials later, use **Edit** in the list and enter both
again. The page **System > GitHub runners** opens the same form for the `runners` App.

Or send `POST /api/v1/admin/integrations`.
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
`PROXCLOUD_GITHUB_BUILDS_LINK_PROJECTS` ([where to set it](#activate-builds)) to the comma-separated exact project IDs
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
When a saved grant is read, it is discarded if its linker is no longer in the project
or has lost the portal's manage permission: functions that build from GitHub then pause
with `repository no longer connected` until another manager connects GitHub.
This is not a background revocation monitor.

If GitHub confirms that an installation is suspended or gone while the portal
polls a branch or prepares an attempt, only sources on that installation pause.
Its pending builds cannot deploy, even if a running worker reports a digest later.
Other installations and the currently serving deployment are unchanged. Connect
again after restoring access. A delayed suspension reply from before the new
connection does not revoke it. A network timeout alone does not revoke access.

| Customer-session endpoint (under `/api/v1`) | Input and result |
| --- | --- |
| `GET /project/{id}/github?purpose=builds` | Read permission. Returns only saved installations and selected repository metadata. |
| `GET /project/{id}/github/branches?linkId=&repositoryId=` | Manage permission, and only where the project may queue builds (below). Lists the branch names of one selected repository. A repository outside the selection is refused before GitHub is asked. |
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

## Offer repository selection for coding tasks

Register the separate `agents` App under **System > Integrations** with the
permissions above. Use the same `https://<client-console>/github/callback`
user authorization callback and request user authorization during installation.
Registration alone does not enable linking. It is offered to the project IDs in
[`PROXCLOUD_CODING_PROJECTS`](configuration.md#coding-tasks), or to all projects
with `*`. It does not require builds or runners to be enabled.

Only a signed-in customer with `project:cloud_resource:manage` can connect,
read the saved selection, or list its branches. The coding tasks selection is
separate from the builds selection. Saving replaces it; saving an empty list
removes it. Reconnect if the App registration is replaced or the person who
linked it no longer has permission to manage the project. Branch reads use a
short-lived token restricted to read-only access to one selected repository.
The other steps before customers can start tasks are in [coding-tasks.md](coding-tasks.md).

## Activate builds

Builds are off until every step below is done. The four process settings are read when the API starts, and every API
replica needs the same values:

| API variable | Compose `.env` key | Unset |
| --- | --- | --- |
| `PROXCLOUD_GITHUB_BUILDS_LINK_PROJECTS` | `GITHUB_BUILDS_LINK_PROJECTS` | No project can connect a repository |
| `PROXCLOUD_GITHUB_BUILD_PROJECTS` | `GITHUB_BUILD_PROJECTS` | No project can queue a build |
| `PROXCLOUD_FUNCTION_BUILD_CANARIES` | `FUNCTION_BUILD_CANARIES` | No site can qualify |
| `PROXCLOUD_GITHUB_BUILD_EXECUTOR` | `GITHUB_BUILD_EXECUTOR` | `false`: no queued build starts |

On Compose, write the keys into `.env` and run `docker compose up -d api`. Keep the JSON on one line in single quotes:

```sh
GITHUB_BUILDS_LINK_PROJECTS=<project id>,<project id>
GITHUB_BUILD_PROJECTS=<project id>
FUNCTION_BUILD_CANARIES='{"pi-<8 hex digits>":{...}}'
GITHUB_BUILD_EXECUTOR=false
```

With Helm, use the variable names in `api.extraEnv`:

```yaml
api:
  extraEnv:
    - name: PROXCLOUD_GITHUB_BUILDS_LINK_PROJECTS
      value: "<project id>,<project id>"
    - name: PROXCLOUD_GITHUB_BUILD_PROJECTS
      value: "<project id>"
    - name: PROXCLOUD_FUNCTION_BUILD_CANARIES
      value: '{"pi-<8 hex digits>":{...}}'
    - name: PROXCLOUD_GITHUB_BUILD_EXECUTOR
      value: "false"
```

On a site that the installer made, the same values go under [`proxcloud.portal_values`](install.md#more-portal-settings).

1. **Prepare the site.** The job scheduler runs (`PROXCLOUD_JOBS_SCHEDULER_ENABLED`; Compose: `--scheduler`): it reads
   branches, starts builds and charges for them. [Managed services](managed-services.md) has sandboxes on a shared node
   group, the container registry, and [functions switched on](managed-functions.md#switching-functions-on), with both
   providers enabled. The installed platform release must pin sandbox chart 0.3.1 or newer and the fetch helper. On an
   existing site [upgrade the platform](managed-services.md#how-to-upgrade) first (**Upgrade to release X**) and wait
   until that run has succeeded: a new portal version leaves the platform on its old release, **Apply this release**
   does not move it, and step 4 answers `400` until then.
2. **Register the builds App** as described at the top of this page.
3. **Configure the replicas.** Set both project lists and the
   [inventory of fixed test addresses](function-build-qualification.md#fixed-reference-inventory) for this
   installation's ID. Leave the executor `false`. The portal never fills in an inventory.
4. **Give the site's consent.** Read [what it accepts](function-build-qualification.md). Then add the block to the
   installation's settings with the API and save them. Go on only when both requests succeed: the last one answers the
   saved settings, and the first error stops the rest.

   ```bash
   # AUTH='Authorization: Bearer <operator token>', API=<api url>/api/v1, ID=<installation id, pi-...>
   saved=$(curl -fsS -H "$AUTH" "$API/admin/platform/installations/$ID") \
     && body=$(jq -e '.data | {name, rev, spec} | .spec.sandbox.functions.builds += {enabled: true, acknowledgeSharedNode: true}' <<<"$saved") \
     && curl --fail-with-body -sS -X PUT -H "$AUTH" -H 'Content-Type: application/json' \
       --data-binary @- "$API/admin/platform/installations/$ID" <<<"$body"
   ```

5. **Check, review the plan and Apply** under **Managed services**. The plan has the row `function-build-isolation`.
   The run ends ready only when the isolation probe of this run has passed. Then
   `GET /api/v1/admin/platform/installations/{id}` shows `status.sandbox.functions.buildProbe` with the ID of that run.
6. **Queue a test build.** Use a project that is in both lists and has this installation's sandbox provider **and** its
   container registry attached in the same location (**Cloud providers**, the **Projects** tab of each). Without the
   registry a build can be queued and never starts. Connect a repository in that project, choose that sandbox location
   on the Functions page and create a function from the repository: its build is `QUEUED`.
7. **Allow starts and verify.** Set the executor to `true` on every replica. The queued build starts at a later pass of
   the scheduler. The site works when that build is `DEPLOYED` and the function answers.

To stop new starts, set the executor to `false` again. Builds that already run go on to their end; an image that is
finished by then is deployed after you set it to `true`. To stop running builds too, switch builds off for the site
(`spec.sandbox.functions.builds.enabled`). A later platform run, a new platform release or a change of a provider needs a
new probe: Apply again.

A `QUEUED` build that cannot start shows why in its `reason`, in the build list and on the function's page:

| Reason starts with | What to do |
|---|---|
| `waiting: the operator has switched build starts off` | Set the executor to `true` |
| `waiting: this location does not offer builds` | Give the site's consent (step 4) and attach its container registry to the project (step 6) |
| `waiting: the location cannot start a build now` | Read the API's log, which has the cause: no room on the machines, a probe that is not current (Apply again), or a cluster that does not answer |
| `waiting: the last attempt did not finish` | Nothing: the next attempt follows |
| `waiting for other builds` | Nothing: the build has its turn later |

## Offer Buildpacks

With Buildpacks a customer builds a function from a repository that has no Dockerfile. It is a second choice beside
Dockerfile builds, off on every site until you switch it on, and it uses the same App, lists, workers, network fence
and isolation probe. The [customer guide](../web/client/src/docs/content/guides/functions.md#without-a-dockerfile) has
the languages and the files each needs.

1. Upgrade all portal replicas before enabling Buildpacks. Finish [Activate builds](#activate-builds) with a Dockerfile
   build that reached `DEPLOYED` and the executor set to `true`. With the executor off no location offers Buildpacks.
2. Check that the installed platform release pins `images.buildpacksBuilder` and `images.buildpacksRun`. If it does not,
   the option is greyed out: [upgrade the platform](managed-services.md#how-to-upgrade) first. The platform BOM of this
   release does not pin the two images yet, so no site can offer Buildpacks with it. Use only a pair that
   [passed on a site](function-build-qualification.md#qualifying-a-release-for-buildpacks).
3. In the admin console open **Managed services**, the location's **Functions** settings, and under **GitHub Builds**
   tick **Allow Buildpacks (no Dockerfile)**. Save. With the API, send the request of step 4 above with
   `+= {buildpacks: true}` in the `jq` expression.
4. Run **Check**, review the plan and **Apply** right away. **Every save of these settings ends the site's
   qualification: no build starts, Dockerfile builds too, until an Apply has passed the isolation probe again.**
5. In a project of both lists, `GET /api/v1/project/{id}/service` now has `functions.buildpacks: true` on the sandbox
   service, and the customer's form has the choice **Build method**. Build one small app and open its URL.

The worker pulls the run image (about 0.7 GB on disk) for each build. The node can cache the builder (about 1.9 GB
compressed and 5 GB on disk). On a slow connection, pull the builder by digest on the sandbox machines beforehand.
Pulls count toward the 30-minute deadline; [billing](#what-a-build-costs) covers only the verified interval.

**To stop offering it**, clear the box (or set `buildpacks` to `false`), save, Check and Apply. New Buildpacks source
requests and **Build latest** return `409`. Open attempts stop, and their builds say so. They do not start again by
themselves: choose **Build latest commit** once the site offers Buildpacks again. Branch polling, queued starts and pending rollout
claims pause until the site offers Buildpacks again. Running functions, history, rollback, disconnect and deletion
remain available. Dockerfile builds start again once Apply passes the probe.

### Before you go back to a portal version without Buildpacks

The older version does not recognize the pod of a Buildpacks build: it would never store its log or delete it. So let
the **new** version finish first, with its job scheduler on:

1. Switch Buildpacks off at every site, as above.
2. Disconnect the source of every function that builds with Buildpacks, choose **Dockerfile** for it, or delete the
   function if it has never been deployed.
3. Wait until this query on the portal's database returns no row. It lists the builds that still run, roll out or wait
   for their log and cleanup, and the functions that step 2 has missed:

   ```sql
   SELECT 'build' AS kind, id, doc->>'state' AS state FROM function_builds
   WHERE doc->>'buildMethod' = 'buildpacks'
     AND (doc->>'openAttempt' IS NOT NULL OR doc->>'cleanupPending' = 'true'
          OR doc->>'state' IN ('QUEUED', 'BUILDING', 'BUILT', 'DEPLOYING'))
   UNION ALL
   SELECT 'function', id, 'has a Buildpacks source' FROM functions
   WHERE doc->'sourceBuild'->>'buildMethod' = 'buildpacks';
   ```

   A build leaves the list some minutes after it has ended. One whose cluster does not answer stays up to 24 hours;
   then the portal gives up and logs `gave up the cleanup of an attempt`.
4. On the cluster with the sandbox machines, check that no pod with a `creator` stage is left:

   ```sh
   kubectl -n sbx-build get pods -l proxcloud.io/function-id \
     -o custom-columns='NAME:.metadata.name,STAGES:.spec.initContainers[*].name'
   ```

   If one is left, the portal gave up on it: see [below](#remove-a-build-pod-the-portal-gave-up-on).
5. Stop every replica of the new version and go back as in
   [Going back from 0.20.0](../deploy/charts/proxcloud/README.md#going-back-from-0200): a version before 0.20 starts only on a
   dump of the portal database from before the upgrade.

Images that are already deployed go on running. The old version cannot change
a platform whose release it does not know: for the next Check, Apply or upgrade of that site, use the newer version again.

#### Remove a build pod the portal gave up on

The portal deletes a build pod only when it is the very pod it recorded and has ended, or is 35 minutes past its start. Do the same by hand, one pod at
a time, once the cluster answers. **If a check below fails, do not delete the pod.** Once it has ended it can stay: it
runs nothing and does not count as a running build.

1. Read what the portal recorded, with the pod's name from the list in place of `build-ATTEMPT`:

   ```sql
   SELECT concat_ws(' ', 'build-' || (a->>'id'), a->>'podUid', doc->>'serviceId', doc->>'projectId',
                    doc->>'functionId', doc->>'registryId', b.id, doc->>'commit') AS recorded
   FROM function_builds b, jsonb_array_elements(doc->'attempts') a
   WHERE 'build-' || (a->>'id') = 'build-ATTEMPT' AND a->>'podUid' <> '' AND a->>'cleanedAt' IS NOT NULL;
   ```

   No row: the pod is not proven to be the portal's.
2. Read the same from the cluster. It must print one line that is **equal to the recorded one**. It prints nothing while
   the pod has not ended; wait then.

   ```sh
   POD=build-ATTEMPT
   kubectl -n sbx-build get pod "$POD" -o json | jq -r '
     select(.status.phase == "Succeeded" or .status.phase == "Failed") | .metadata
     | [.name, .uid, .labels["proxcloud.io/service"], .labels["proxcloud.io/project"],
        .labels["proxcloud.io/function-id"], .labels["proxcloud.io/function-build-registry"],
        .annotations["proxcloud.io/build-operation"], .annotations["proxcloud.io/function-build-commit"]] | join(" ")'
   ```

3. Delete exactly that pod. Take the UID, the second word, from the **database** line. If another pod has taken the
   name since, the cluster answers `Conflict` and deletes nothing: stop there. Do not use `kubectl delete pod`, which
   goes by the name alone.

   ```sh
   RECORDED_UID='<second word of the database line>'
   jq -n --arg uid "${RECORDED_UID:?}" '{apiVersion: "v1", kind: "DeleteOptions", preconditions: {uid: $uid}}' \
     | kubectl delete --raw "/api/v1/namespaces/sbx-build/pods/${POD:?}" -f -
   ```

4. The source link (ConfigMap) and the registry login (Secret) belong to the pod and go with it. After a minute this
   must print nothing:

   ```sh
   kubectl -n sbx-build get "pod/$POD" "configmap/$POD" "secret/$POD-push" --ignore-not-found -o name
   ```

   If one of the two is still there, leave it and find out why the cluster's garbage collector has not removed it.

## Queue a function from a branch

**Everybody who can push to this branch can change what this function runs,
and that code can read the function's secrets.** Choose a protected branch.
Only the latest observed head is queued, not every push. A new function with
only a source has no serving deployment until a build succeeds, so
[activate builds](#activate-builds) on the site first.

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
with backoff. For a repository without a Dockerfile, at a location that
[offers Buildpacks](#offer-buildpacks), send `"buildMethod":"buildpacks"` and leave
`dockerfile` out. Omit `autoDeploy` or set it false to request only the first head.
`GET /api/v1/project/{id}/functions/{fn}/builds` returns up to 20 recent records.
`POST` there resumes a rollback-paused source and requests a fresh poll, even
for the same commit. A manager can send `source: null` to disconnect, keeping
the current image. Before a first image exists, supply an image in that PATCH
or delete the function. Edits to settings alone do not queue a build.

## Worker contract (off by default)

Without a separately registered, qualified executor the queue does not start
pods. The scheduler reserves at most one open attempt per function, two per
project and one per location (a fixed limit). A project can start 20 attempts per
rolling hour, including retries and attempts of deleted functions. Each build
has up to three attempts. Where GitHub, the registry or the cluster did not
answer before the pod was made, the second attempt follows 5 minutes and the
third 20 minutes after the one before. An attempt is metered like a sandbox (1 CPU, 2 GiB
RAM, 10 GiB disk) only from observed container start. Superseded work still
counts. Leave the scheduler and observer installed when disabling starts.
Switching builds off for the site stops active attempts and blocks rollout
claims. A failed check of that setting defers new work without treating a
temporary read error as a request to stop an existing attempt.

A cluster that stops answering, or a sandbox machine that is lost during a
build, keeps its attempt open for 35 minutes from the start, the longest time a
build can take. Then the attempt is closed as lost and charged only through the
last verified running time: a machine that is not `Ready` verifies nothing.
Other locations go on building meanwhile. The build stays `QUEUED` for another
attempt until the pod of the lost one is deleted. The worker tries that for a
day. On a lost machine the pod is shown as `Terminating` until the machine
returns or its Node is removed. It holds up no other build.

An attempt that was over its own disk limit ends the build at once, with the
reason `the build needed more disk space than a build may use`: the same commit
would only reach the limit again. An attempt that had to go because its machine
ran short of disk or memory is tried again.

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

Buildpacks builds have the same rates and limits and no extra charge. The
builder and run images are pulled after the first container, so that time is
part of the charged minutes once a later container has started. The operator pays for
the mirrored images and their space on the machines.

The executor receives a short-lived GitHub archive URL for the frozen commit
and a separate push login for one attempt tag. Neither belongs in build logs.
The project manager should also avoid printing sensitive data during builds:
automatic log redaction cannot recognize every secret. Project readers can
retrieve archived output from `GET /api/v1/project/{id}/functions/{fn}/builds/{build}/log`,
which has nothing of an attempt until it has ended and its log is stored.
The worker records log loss if capture cannot complete within ten minutes.
Each rollout uses the push digest in the project's own registry, not a tag.
A busy rollout or a suspended function holds a built image for a later pass.

### What the executor checks before a start

`PROXCLOUD_GITHUB_BUILD_EXECUTOR` defaults to false. The observer remains
registered when starts are off. The queue and linking switches do not imply
permission to dispatch. Even with all process switches on, the dispatcher
requires separate site consent, shared placement, managed functions and a
paired registry, current provider and firewall configuration, sandbox node
capacity, and a function-specific network probe for the current platform run
and BOM. The template worker's readiness bit does not qualify a function build.
Before each start the portal also compares the live egress policy and verifies
that dry-run pod creation without gVisor is denied by the named admission rule.

An approved platform run makes that probe
([how a site qualifies](function-build-qualification.md)); do not write its
result by hand. The steps are under [Activate builds](#activate-builds). On a qualified shared site gVisor is the one
wall between the customer's build code and a node of the platform cluster.

The fetch helper keeps symbolic links that stay inside the repository. It rejects
a link that leaves it (absolute targets included), hard links, special archive entries,
multiple top-level directories, over 100,000 entries and more than 1 GiB of
compressed or expanded archive data. GitHub's archive has no submodule content. Only fetch receives the archive URL;
only the trusted push stage gets the attempt login. Buildpacks uses the builder
and run image pinned in the installed release, not the Dockerfile registry mirrors.
For Dockerfile builds, Kaniko is pinned separately at the repository's known v1.29.4 digest. Its explicit confinement switches are
the upstream [v1.29.4 feature flags](https://github.com/osscontainertools/kaniko/blob/v1.29.4/pkg/config/featureflags.go).
The default public-base mirror is `mirror.gcr.io`, which can see the requested
image names; an explicit empty list disables mirroring.
