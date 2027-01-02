# Functions API

This reference covers the project routes behind **Platform → Functions**, under the configured ProxCloud API prefix (normally `/api/v1`). The [Functions guide](/docs/guides/functions) describes the controls.

Functions are offered only where the operator has enabled them. You can name a container image or, in a project enabled for GitHub Builds, select a connected repository as the source. Field names are matched in their exact letter case: `Port` or `Image` is refused.

## Basics

| | |
|---|---|
| Auth | A signed-in session or an API token, as for every project route. The project in the URL is authoritative |
| Permissions | List, get, deployments, logs and reading a custom domain need `project:cloud_resource:read`. Everything else needs `project:cloud_resource:manage`; adding a custom domain also needs `project:cloud_resource:api_access` |
| Content type | `application/json` |
| Answers | The normal ProxCloud data envelope. The shapes below are its `data` value |
| Ids | `{id}` is the project id. `{fn}` is the function id: `fn-` and 16 hexadecimal digits |
| Times | RFC 3339, UTC |

| Route | Purpose |
|---|---|
| `GET /project/{id}/functions` | list; with `?location=` and the id of a compute service, without the functions of another location |
| `POST /project/{id}/functions` | create and deploy |
| `GET /project/{id}/functions/{fn}` | get one, with what an unfinished rollout is waiting for |
| `PATCH /project/{id}/functions/{fn}` | change it |
| `DELETE /project/{id}/functions/{fn}` | delete |
| `GET /project/{id}/functions/{fn}/deployments` | the 10 newest deployments |
| `POST /project/{id}/functions/{fn}/rollback` | roll back to an earlier deployment |
| `POST /project/{id}/functions/{fn}/action` | `suspend` or `resume` |
| `GET /project/{id}/functions/{fn}/logs` | logs of the running instances |
| `GET /project/{id}/functions/{fn}/domain` | the custom domain, with its status and the DNS record it needs |
| `POST /project/{id}/functions/{fn}/domain` | add a custom domain |
| `DELETE /project/{id}/functions/{fn}/domain` | remove it |
| `GET /project/{id}/functions/{fn}/builds` | newest 20 builds (requires GitHub Builds) |
| `POST /project/{id}/functions/{fn}/builds` | request the latest branch head; no body; returns `{ "requested": true }` |
| `GET /project/{id}/functions/{fn}/builds/{build}/log` | archived attempts and stage logs for this build; an attempt has `archived: false` and no stages until it has ended and its log is stored |

## Where functions are offered

`GET /project/{id}/service` lists the project's services. The sandbox service carries a `functions` value only where functions are enabled. The console shows its menu entry and page on exactly that value.

```json
"functions": {
  "domain": "functions.example.com",
  "minInstances": 0, "maxMinInstances": 0,
  "idleSeconds": 300, "minIdleSeconds": 60, "maxIdleSeconds": 3600,
  "maxCpuMillis": 2000, "maxMemoryMi": 4096, "maxFunctions": 20,
  "maxInstances": 5, "defaultConcurrency": 50, "maxConcurrency": 1000
}
```

Values are examples, not fixed platform limits. A limit that is not stated has the value shown here. `minInstances` is the location's floor (`1` keeps one instance of every function running), `maxMinInstances` the highest `minInstances` a function may ask for, and `maxInstances` the highest `maxInstances` a function may set.

Where the location offers your project public access, the value also has `publicDomain`: a public function answers at `https://<first label of its host>.<publicDomain>`. Where you can also add a custom domain it has `"customDomains": true`.

Where functions are not offered, every route that creates or changes something answers **403** `functions are not offered here`. The `GET` routes and `DELETE` still answer, so that a function left from before can be read and removed. Where the platform is not set up for functions at all, the routes answer **503** `functions are not configured`.

## The function object

```json
{
  "id": "fn-3b1f0c9a7d2e4f60",
  "serviceId": "<id of the sandbox service it runs on>",
  "name": "hello-api",
  "image": "registry.example.com/acme/hello@sha256:<64 hexadecimal digits>",
  "port": 8080,
  "cpuMillis": 250,
  "memoryMi": 256,
  "env": { "LOG_LEVEL": "info" },
  "secretNames": ["DB_PASSWORD"],
  "secretsSetAt": { "DB_PASSWORD": "2026-11-14T09:00:00Z" },
  "registryAuth": { "server": "registry.example.com", "username": "bot", "setAt": "2026-11-14T09:00:00Z" },
  "imageFollow": { "tag": "main", "paused": true },
  "minInstances": 0,
  "idleSeconds": 300,
  "maxInstances": 1,
  "concurrency": 50,
  "host": "hello-api-3fa9c1.functions.example.com",
  "url": "https://hello-api-3fa9c1.functions.example.com",
  "status": "IDLE",
  "instances": 0,
  "suspended": false,
  "currentDeployment": { "id": "…", "seq": 2, "image": "…", "deployedAt": "2026-11-14T09:00:08Z" },
  "lastActiveAt": "2026-11-15T16:20:00Z"
}
```

- `name`: `^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$`, unique in the project, never changed. The host is the name, `-`, six hexadecimal digits and the location's domain. A host is never given out twice.
- `image`: any reference the platform's machines can pull. The registry must be a DNS name, not an IP address and not `localhost`. An image of the project's own container registry comes back with the digest its tag named when it was deployed: `<host>/<project id>/<repository>:<tag>@sha256:…`.
- `cpuMillis`: `250`, `500`, `1000`, `2000`, then whole vCPUs, up to the location's limit. `memoryMi`: `256` up to the limit.
- `env`: values are blank for a caller who may not manage the project's resources. `PORT` is reserved: it is set from `port`.
- `maxInstances`: `1` unless the request sets it. `concurrency` is the number of requests in flight one instance is meant to take: a scaling target, not a limit.
- `status`: `BUILDING` while a source-backed function waits for its first image; otherwise `DEPLOYING`, `READY`, `IDLE`, `SUSPENDED` or `FAILED`. A build has its own state, independent of the function that is serving. `reason`, on a single-function read, says what an unfinished rollout is waiting for.
- `lastError`: why the newest deployment failed. It is one of a fixed set of sentences, never the registry's or the cluster's own text.
- While `status` is `DEPLOYING` after an update or a rollback, the object still shows the image and configuration that are serving. The deployment being rolled out is the first entry of `GET …/deployments`. A function that has never served shows what its create asked for.
- `instances`: the instances that are ready now. A suspended function shows `0`, also while its instances are shutting down. A suspend that answered an error may have stopped nothing: the function then shows the instances that still run, until the platform stops them.

### Secrets

Secrets are write-only. A request carries `secrets`, an object merged into what is stored: a string sets or replaces that name, `null` removes it, names left out stay.

```json
{ "secrets": { "API_TOKEN": "…", "OLD_TOKEN": null } }
```

No route returns a value: the function object lists `secretNames` and `secretsSetAt` only. A secret is given to the function as an environment variable; a name cannot be both in `env` and a secret, and `PORT` cannot be a secret. A change of secrets rolls out a new deployment. Secrets are not versioned: a rollback runs with the current ones.

A request body that cannot be read is refused without being echoed, because it may hold a secret. A value of the wrong type is answered with the route's own name of the field that holds it, such as `env: invalid value`, and never with the value or with the name of a variable or secret. Audit records carry secret names, never values.

### Private registry

`registryAuth` is `{ "server", "username", "password" }`. `server` is optional and defaults to the registry of the image. The password is write-only and is needed whenever `registryAuth` is sent. `null` removes the stored credentials; leaving the field out keeps them. The function object returns `server`, `username` and `setAt`, never the password.

An image of the project's own container registry needs no `registryAuth`: the platform pulls it with a login of its own, and a request that sends an object with it is refused with **400**. So is an image of another project there, and one that does not exist. Stored credentials for another registry are removed once such a deployment works. A later rollback to the image they were for needs `registryAuth`: the credentials again, or `null`. Each new deployment of such an image needs the registry: **503** while it does not answer.

The credentials must be for the registry of the image. A request that changes the image to another registry must replace or remove them in the same request, or it is refused. The platform does not verify the credentials: a deployment that cannot pull fails, and says so with a fixed sentence.

### Following a tag

`imageFollow` is `{ "tag", "paused" }`: the tag of the image's repository that the function follows. The function object has it once a tag was chosen. Only an update takes it.

```json
{ "imageFollow": { "tag": "main" } }
```

The platform deploys the function with the image the tag names, by digest: within about a minute, and not within 5 minutes of its last deployment. It does so again whenever the tag names another image. A function that was deployed by tag is deployed once more even when the image is the same: from then on only the followed tag decides what runs. `paused: true`, sent with the tag, switches that off and keeps the tag. `null` ends it. Leaving the field out keeps the choice. A rollback that succeeds sets `paused`. The request itself deploys nothing.

- The image must be public and name `docker.io`, `ghcr.io` or `quay.io` as its registry, for example `docker.io/library/nginx`. Otherwise the request is refused with **400**. The tag is not looked up: one that does not exist, or needs a login, changes nothing.
- A tag is followed for the image that serves. While a deployment is in progress, and before a first one has worked, choosing or resuming answers **409**. Send it without a change that deploys, or it is refused with **400**. You may send `image` with it to say which image you mean: if the function has another one by now, the answer is **400**.
- Sent alone, pausing and `null` are accepted at any time, also during a deployment and while the function is suspended. A deployment that has begun goes on.
- Sent together with other changes, they are refused with them, for example with **409** during a deployment: the tag is then still followed. An error does not always mean that they were refused: when it came after the change was recorded, for example because the deployment could not be started, they stay in force, and the status code does not tell. So to stop a tag at once, send the pause or `null` in a request of its own, and then the other change. After an error, read the function: its `imageFollow` is what is in force.
- While a tag is followed, a request with another `image` or with `registryAuth` is refused with **400**, unless it also sends `imageFollow` as `null` or paused. After the first deployment by the tag the function's image is `<repository>@sha256:…`, so the `repository:tag` it was created with counts as another image: leave `image` out of your updates.
- Whoever can push to the repository decides what the function runs, with its secrets.

## Create

**GitHub Builds.** With a customer sign-in, `GET /project/{id}/github?purpose=builds` returns this project's granted installations and repositories. Linking alone does not enable builds. Where builds are enabled, a project manager can list the branches of a granted repository with `GET /project/{id}/github/branches?linkId=12&repositoryId=45` (`{ "branches": ["main"] }`). Where builds are enabled, a create can replace `image` with `source`; a PATCH can attach or replace `source`. Use the decimal installation ID as a **string** and the repository ID as a **number**:

```json
{ "source": { "linkId": "12", "repositoryId": 45, "branch": "main", "rootDir": "", "dockerfile": "Dockerfile", "autoDeploy": false } }
```

Do not include `image`, `registryAuth` or `imageFollow` alongside a chosen source. End any followed tag first. Saving a source requests one build even with `autoDeploy: false`; `true` also watches future branch changes. `source: null` disconnects; a function without an image needs a replacement image in that request. The source readback may include `paused`, `sourceError`, `buildId` and `head`: these are not inputs. Build history may include a verified output `digest` and `deploymentId`. Use the usual rollback route with a **deployment** ID, not a build ID. A successful rollback pauses the source.

In a project that has functions in several locations, name the sandbox service of the new one with the header `x-service-id` or `?serviceId=`; without it the answer is **400** with the ids to choose from. In every other project there is nothing to send.

`POST /project/{id}/functions` takes `name` and `image`, and optionally `port` (8080), `cpuMillis` (250), `memoryMi` (256), `env`, `secrets`, `registryAuth`, `idleSeconds`, `minInstances` (0), `maxInstances` (1) and `concurrency`. A number that is left out gets its default. A number sent as `0` is refused with its range, not read as the default (`minInstances` takes `0`). It answers the function object with `status` `DEPLOYING`; poll the function until the status changes. Every few seconds is often enough: the platform looks at a rollout every 2 seconds. A deployment that cannot start is `FAILED` after about two minutes; until then `reason` says what it is waiting for.

### Without a Dockerfile

Where the sandbox service in `GET /project/{id}/service` carries `"buildpacks": true` in its `functions` value, a source can have `"buildMethod": "buildpacks"`. The value is there only for a caller with `project:cloud_resource:read`. Leave `dockerfile` out entirely:

```json
{
  "name": "hello-java", "port": 9090, "memoryMi": 1024,
  "source": { "linkId": "12", "repositoryId": 45, "branch": "main", "rootDir": "", "buildMethod": "buildpacks", "autoDeploy": false }
}
```

- Without `buildMethod` a source is built from its Dockerfile. Nothing detects Buildpacks by itself, and a Buildpacks build never falls back to a Dockerfile.
- `buildMethod` takes only `buildpacks`, and a request with `dockerfile` beside it is refused with **400**. The function object and its builds show the method.
- The image starts the app: `command` and `args` must be empty. To switch a function that has them, send `"command": [], "args": []` in the same `PATCH`. The current image keeps them until the new one serves.
- The app listens on `0.0.0.0` and the port in `PORT`. Java needs `memoryMi` of at least `1024`, not the default.
- Where the location does not offer it, saving such a source and `POST …/builds` for one answer **409** `Buildpacks are not available at this location.` Reads, rollback, `source: null` and delete still work.

The [guide](/docs/guides/functions#without-a-dockerfile) lists the files each language needs.

## Update

`PATCH /project/{id}/functions/{fn}` takes the same fields except `name`, and `imageFollow` (see **Following a tag** above). Send only what changes. `env` replaces the whole map; `secrets` is merged.

A change of `image`, `port`, `cpuMillis`, `memoryMi`, `env`, `secrets` or `registryAuth` rolls out a new deployment. If it does not become ready, the function stays on its current deployment and `lastError` says why. `idleSeconds`, `minInstances`, `maxInstances`, `concurrency` and `imageFollow` apply without a deployment.

## Deployments and rollback

`GET …/deployments` returns the newest first:

```json
{
  "id": "…", "functionId": "fn-3b1f0c9a7d2e4f60", "seq": 2,
  "image": "registry.example.com/acme/hello:1.1",
  "imageDigest": "sha256:<64 hexadecimal digits>",
  "port": 8080, "cpuMillis": 250, "memoryMi": 256,
  "env": { "LOG_LEVEL": "info" }, "secretNames": ["DB_PASSWORD"],
  "rollbackOf": 1,
  "state": "ACTIVE",
  "createdAt": "2026-11-14T09:00:00Z", "finishedAt": "2026-11-14T09:00:08Z"
}
```

`state` is `DEPLOYING`, `ACTIVE`, `SUPERSEDED` or `FAILED`; a failed one carries `message`. `imageDigest` is the digest the deployment's first ready instance ran.

`POST …/rollback` takes `{ "deploymentId": "…" }` and deploys that deployment again as a new one. Only a `SUPERSEDED` deployment can be rolled back to. The rollback deploys the recorded digest (`repository@sha256:…`), also where the deployment named a tag, with the deployment's size, port and environment but the function's current secrets and registry credentials. It may carry `registryAuth` as an update does: `null` removes credentials that are for another registry than that image.

A function deployed by tag pulls the tag again whenever an instance starts, so a later instance of the same deployment can run another image. Deploy by digest to rule that out.

## Suspend and resume

`POST …/action` takes `{ "action": "suspend" }` or `{ "action": "resume" }`. A suspended function runs no instance, is not billed, and answers its callers 503.

## Custom domain

A public function can have one host name of its own. `POST …/domain` takes `{ "hostname": "api.example.org" }` and nothing else, and answers **202**. Sending the same name again answers the same domain. To change the name, remove the domain first.

```json
{
  "hostname": "api.example.org",
  "url": "https://api.example.org",
  "status": "PENDING_DNS",
  "reasonCode": "DNS_MISSING",
  "trafficRecord": { "type": "CNAME", "name": "api.example.org", "target": "xfd-<32 hexadecimal digits>.<publicDomain>" },
  "checkedAt": "2026-12-31T09:00:00Z",
  "removalAt": "2027-01-07T08:58:00Z"
}
```

Create `trafficRecord` at your DNS provider and keep it: it proves the name and carries its traffic. The certificate needs a DNS setup of its own, see the [guide](/docs/guides/functions#custom-domains). Checks run about once a minute, so poll `GET …/domain` no more often than every few seconds. It answers **404** when the function has no custom domain.

`removalAt` is there while the CNAME is not right: from that time on, the next check that finds the CNAME wrong or missing removes the domain. A check without a usable answer does not. It is seven days after you added it or after the last check that found it right, and for a name that was proved before, seven days after the wrong CNAME was first seen. A domain added again gets a new `target`.

| `status` | Meaning and `reasonCode` |
|---|---|
| `PENDING_DNS` | The CNAME was not seen yet: `DNS_MISSING`, or `DNS_UNAVAILABLE` when public DNS gave no usable answer. No code before the first check |
| `ISSUING` | The name is proved and its certificate is on the way: `CERT_PENDING`, `CERT_DNS` (the platform cannot write or see the DNS-01 record), `CA_RETRY`, `DELIVERY` |
| `ACTIVE` | The domain is served. `DNS_UNAVAILABLE` and `CA_RETRY` are warnings here. `certificateNotAfter` is when the current certificate ends |
| `BLOCKED` | The domain is not served: `NOT_ELIGIBLE` (the function is private or suspended, the project cannot be billed, or the location no longer offers it), `IN_USE`, `EDGE_FULL`, `DNS_LOST`, `CERT_QUOTA`, `CERT_UNAVAILABLE`, `DELIVERY` |
| `REMOVING` | The domain was removed. The name is free again after about 15 minutes |

`DELETE …/domain` answers **202** without a body, and **204** when there is none. It works in every state, also for a suspended function or project. Delete the CNAME afterwards. The function's `url` and its public host stay as they are.

## Logs

`GET …/logs?tail=200` answers `{ "logs": "…" }`: the newest lines the running instances wrote to standard output and standard error. An idle function has none. Members with read permission can read the logs, so a function must not print its secrets.

## Calling a function

The URL answers on the platform's network only, with the platform's certificate. There is no credential, no rate limit and no caller authentication in front of it: whoever reaches the address and knows the URL can call the function, and every call can start an instance that the project pays for. A function that needs authentication checks it itself.

A request to an idle function starts an instance and waits up to about 50 seconds for it. After that the caller gets **503** with `Retry-After: 2`. When many requests already wait for the same function to start, a further one gets that 503 at once. A suspended function answers 503 at once.

All functions of all projects share one parent domain. Do not set cookies with that parent as their `Domain`.

## Errors

| HTTP | When |
|---|---|
| 400 | An invalid field, a field the route does not take (`<field>: unknown field`), a field sent twice, a value of the wrong type (`<field>: invalid value`), a number sent as `0`, an empty body, a renamed function, a rollback target that is not `SUPERSEDED`, an unknown action, a name that is both an environment variable and a secret, registry credentials for another registry than the image, a tag that cannot be followed |
| 400 | A Dockerfile source is selected in a project without builds, the selected repository is not connected, or a Buildpacks request includes `dockerfile` or overrides the image launcher |
| 403 | No permission on the project; functions are not offered here (create, update, rollback and the actions); the project or its billing profile cannot be billed |
| 403 | A custom domain is added to a function that cannot be public now |
| 404 | An unknown function or deployment, or another project's; the function has no custom domain |
| 409 | The name is already used in the project; a deployment of the function is already in progress; a tag is chosen before a deployment has worked; Buildpacks are not available at this location; the function already has another custom domain or is removing one; `PROJECT_LIMIT`: the project has five custom domains; a custom domain is added in a suspended project |
| 429 | The project has as many functions as it may have, or its function limits are used up |
| 503 | Functions are not configured; a custom domain is added where no certificate authority is set up; a secret or a registry password cannot be stored because the platform has no key for it (nothing is stored); the cluster cannot be reached |

No error message contains a secret value or a registry password.

## Billing

A function is billed per minute for the CPU and memory of each running instance. A running period is rounded up to whole minutes. The idle wait before a stop is billed, and a deployment that changes the size is billed at the larger of the two sizes while it rolls out; an idle or suspended function is not. A start that never becomes ready is stopped within about two minutes and bills nothing. See [the guide](/docs/guides/functions) for the details.
