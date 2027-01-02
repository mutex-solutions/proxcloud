# Functions

**Platform → Functions** runs a container image of yours behind a stable HTTPS URL. A function stops when no request has arrived for a while and starts again on the next request, so it costs nothing while it is idle. It is meant for small HTTP services: webhooks, internal APIs, model front ends.

Functions are offered only where your operator has enabled them. If the menu has no **Functions** entry, the project has no location that runs functions: ask your operator.

A function runs an image that you name or, where enabled, builds from a connected GitHub repository. Where your operator offers the **Container registry**, a function can run the images your project keeps there.

## Before you rely on a function

The page shows these notes below the list. Read them once.

- **Who can call it.** There is no login in front of the internal URL. Whoever can open a connection to the platform's function address and knows the URL can call it, and the six characters after the name are not a secret. A machine of yours (a server or a Kubernetes cluster of your project) reaches it where your operator routes your network to that address; a workstation reaches it over a network the site routes there. If callers must prove who they are, check a header or a token in the function itself. On most installations a sandbox or another function cannot call it, because their outbound traffic to the platform's private addresses is blocked.
- **Callers cost you.** Every request keeps the function awake, and under load it runs up to its **Maximum instances**. Whoever sends the requests, your project pays for the instances that run. A new function runs one instance at most. Raise the maximum only when you need it.
- **The certificate.** The URL is served with the platform's own certificate. Where your operator did not install a publicly trusted one, a client must trust the platform's certificate authority before it can call the function. Ask your operator for it.
- **Cookies.** Every function of every project is served under one parent domain. Never set a cookie with that parent as its `Domain`: every other function, of any project, would receive it. Leave the `Domain` attribute out, so a cookie stays with your function's own host.
- **Secrets and logs.** A function can read its secrets, so it can print them, and what it prints is in its logs. Every member who can view the project's resources can read the logs, read-only members too. See **Secrets** below for how a secret is kept.

## Creating a function

1. Select **New function**.
2. Give it a **Name**: lowercase letters, digits and `-`, starting with a letter, at most 40 characters. The name starts the function's URL and cannot be changed later.
3. Enter the **Image**. The registry must be named by a DNS name, not by an IP address and not as `localhost`, and the platform's machines must be able to reach it. Prefer a digest (`repository@sha256:…`), see **Tags and digests** below. To run an image of your project's own registry, choose the repository and the tag under **From my registry** (see **Images from your own registry** below).
4. Choose **CPU** and **Memory (MiB)**, and the **Port** your server listens on (8080 by default).
5. Optionally add **Environment variables**, one `NAME=value` per line. `PORT` is set for you from the port, so you cannot set it yourself.
6. Optionally add **Secrets** (see **Secrets** below).
7. If the image is in a registry that needs a login, fill in **Private registry** (see **Private registry** below).
8. Optionally change **Stop after idle (seconds)**, and raise **Maximum instances** (see **Scaling on load** below).
9. Select **Create function**.

The status is **Deploying** until one instance answers on the port, then **Ready**. The **URL** column shows the address, for example `https://hello-api-3fa9c1.functions.example.com`, with a button that copies it.

What your image must do:

- Serve HTTP on the port you gave, on all interfaces (`0.0.0.0`), not only `localhost`.
- Start quickly. A deployment that is not ready within about two minutes fails.
- Keep no state on disk. Files are lost whenever the instance stops, and an instance has 1 GiB of disk for its own files.

## Public access

Where your operator offers public access for the function's location and project, open **Details and deployments**, then **Overview**. Choose **Make public with caller token**. The native public URL uses the same host label under the location's public domain. The original internal URL in the list and details does not change.

Both public URLs use the same caller policy. Choose **Allow anonymous calls…** only if anyone on the internet should be able to call the function without a token. Those requests can start instances that your project pays for. **Make private** turns off both public URLs without changing the internal URL.

### Caller token

Use the existing `POST /api/v1/project/{id}/functions/{fn}/token` API to mint the token. It is shown only in that response; store it securely and send it in the `Proxcloud-Function-Token` request header. Minting again replaces the old token. A function that requires a caller token rejects public calls until a token is set. Adding or removing a domain never mints or changes a token.

## Custom domains

Where custom domains are offered, make the function public and enter one subdomain you control, such as `api.example.com`, under **Custom domain**. Adding requires cloud resource management and API access permission. A reader can see an existing binding; a manager can remove it without API access permission.

Set up two separate DNS jobs:

1. **Traffic and ownership:** At your DNS provider, create the CNAME at the exact name shown and paste the copied target. Use DNS-only mode: do not proxy or flatten the record. Keep this CNAME in place as long as you use the binding. Apex names, wildcards and internationalized names are not supported.
2. **Certificate issuance and renewal (DNS-01):** Set up a [project DNS token](/docs/guides/load-balancers#a-certificate-the-portal-gets-and-renews) or a [connected DNS zone](/docs/guides/dns) where the platform can write the proof. Without either, the panel shows a record to add where your location offers it: once the traffic CNAME is found and the certificate waits for its proof, add the `_acme-challenge` CNAME shown (**Name**, **Type** and **Target**) at your DNS provider. You can also connect a DNS token there. The certificate goes on by itself once the record is seen. Keep this record in place, separately from the traffic CNAME. The platform renews the certificate automatically; keep the proof path working for renewal.

Wait for **Active** before using the custom HTTPS URL. The panel shows status and certificate expiry. Each function can have one binding; each project can have five across locations, including drafts. Each edge can serve up to 32 claimed names. The certificate of each proved domain counts toward the project's limit of 50 certificates, although the **Certificates** page does not list it.

**A domain whose traffic CNAME is not right is removed after seven days.** For a new domain they count from when you added it, or from the last check that found the CNAME right. For one that was proved before, they count from when a wrong or missing CNAME was first seen, and start again if public DNS gives no usable answer in between. The panel shows the date. From then on, the next check that finds the CNAME wrong or missing removes the domain; a check without a usable answer never does. A domain whose CNAME is right stays, also while it waits for a free slot at a full location. After such a removal you can add the domain again. It then gets a new CNAME target, so change the record too.

Suspending the function or project, making the function private, or losing the location's public offering stops public serving without removing the binding. To detach it, choose **Remove domain…**, confirm, then delete the traffic CNAME at your DNS provider. Removal can take time; wait until the binding disappears before adding another. Neither attaching nor removing a domain changes the native URLs. There is no separate domain or certificate charge; requests use normal function billing.

## Building from GitHub

Connect your GitHub installation on the Functions page and select the repositories this project may use. The connection and the ability to build are enabled separately. If **New function** offers **Build from a GitHub repository**, choose a repository, branch and build context directory instead of an image. Use the default Dockerfile path, change it, or select [Buildpacks](#without-a-dockerfile) if available. The branch list comes from GitHub and starts on the repository's default branch. If it cannot be loaded, load it again or type the name. To attach a source to an existing function, open **Details and deployments → Builds**.

Saving the source requests the current branch head. Leave automatic builds off for a one-time build, or turn them on to deploy later branch changes. Whoever can push to that branch can then change the code that runs with the function’s secrets. Use **Build latest commit** to request the head again; it supersedes older pending builds.

A build has limited disk space. With Buildpacks, the installed dependencies, the build tools' caches and temporary files share 2032 MiB. A Dockerfile build may write 10 GiB. With both, the unpacked repository may take 1 GiB and the finished image 4 GiB. A build that needs more ends with the reason "the build needed more disk space than a build may use" and is not tried again. Use fewer or smaller dependencies, or build the image elsewhere and deploy it by name.

If your operator switches off the way a build is made while it runs, the build stops and its reason says so. Once it is offered again, choose **Build latest commit**.

The **Builds** tab lists up to 20 builds. A queued build is not a running deployment. Expand **Show build logs** for archived attempts; missing or truncated logs are marked. After a verified output is available, the build shows its digest; **View deployments** shows the rollout. To restore an earlier image, roll back to a superseded deployment. A successful rollback pauses the source so the branch does not immediately undo it.

If the project loses its connection to the repository, for example because the person who connected GitHub left the project, the tab stays with the builds and the reason. No new build starts until somebody connects the repository again. To go back to an image, choose **Disconnect source** and then **Deploy new version**. The function keeps serving its current image.

### Without a Dockerfile

Where your operator offers it, **Build method** has a second choice, **Buildpacks (no Dockerfile)**. It finds the language from the files in the build context directory, installs the dependencies and makes the image. There is no choice of language, and nothing switches to Buildpacks by itself: a source stays on **Dockerfile** until you change it. With Buildpacks, a `Dockerfile` in the repository is ignored, and a failed build is never tried again with it.

These are the shapes to start from. The files belong in the build context directory:

| App | Files | How it starts |
|---|---|---|
| Node.js | `package.json`, `package-lock.json` | the `start` script |
| Python | `requirements.txt` with exact versions, `Procfile` | the `web` line, for example `web: gunicorn --bind 0.0.0.0:$PORT app:app` |
| Go | `go.mod`, a `main` package in the same directory | the built program |
| Java (Maven) | `pom.xml` that builds one runnable JAR (a `Main-Class` in its manifest) | the JAR |
| Static site | `public/index.html`, and no `package.json`, `go.mod` or other file of a language | nginx serves `public` |

To create such a function:

1. Select **New function**, then **Build from a GitHub repository**, and choose the repository and branch.
2. Set **Build method** to **Buildpacks (no Dockerfile)**. The Dockerfile path disappears.
3. Keep or change the **Port**. Your app must listen on `0.0.0.0` and the port in the variable `PORT`, not on a fixed one.
4. For Java, raise **Memory (MiB)** to at least 1024. The JVM does not start in the default of 256 MiB.
5. Select **Create function** and follow the build under **Details and deployments → Builds**.

What to know:

- **The image starts your app.** A function built this way cannot have a `command` or `args` of its own. The console says so when the function has them; clear them through the [API](/docs/api/functions#without-a-dockerfile) in the same update.
- **The build does not see your settings.** Environment variables and secrets of the function reach the running app only. Dependencies must be public, and build settings in the repository, such as `project.toml`, are ignored. Every build downloads its dependencies again.
- **Logs.** **Show build logs** has the output of the language's own tools, so a missing package or a compile error is there. It appears shortly after the attempt has ended, not while it runs: choose **Refresh logs** then. Project members with cloud resource read permission can read them. Known credentials are removed, but do not print a secret in a build.
- **A failed build changes nothing that runs.** The function keeps serving its current image.
- **If your operator stops offering Buildpacks**, the function keeps running, and its source, builds and deployments stay visible. You can roll back, choose **Dockerfile**, or disconnect the source, but not start a new Buildpacks build.

### What a build costs

Both build methods cost the same: the minutes in which the build ran, at the location's sandbox rate for 1 vCPU and 2 GiB of memory, rounded up to whole minutes and at most 30 for one attempt. The clock starts when the first container starts and stops at the last verified activity. Waiting for a machine or the first image is free. Pulling images between two verified stages counts. Failed or superseded builds are charged for the time they ran, and retries are charged separately. The image counts for your registry quota, and the running function is billed as any other.

## Tags and digests

A tag can move: `hello:1` today is not always `hello:1` tomorrow.

- A function deployed **by tag** pulls the tag again whenever an instance starts. A later instance, after an idle stop or under load, can therefore run another image than the first one.
- A function deployed **by digest** always runs exactly that image.
- An image from **your project's own registry** is always deployed by digest, also when you choose a tag.
- A **rollback** always deploys the image that the earlier deployment actually ran, by its digest, also where that deployment named a tag. The **Deployments** list shows that digest.

## Following a tag

A function can deploy new images by itself: push to the tag, and the function runs the new image. Open **Details and deployments** → **Deployments**, enter the tag and switch on **Deploy new images of a tag**.

- **When.** The platform looks at the tag every 30 seconds. When the function does not run the image it names, the function is deployed with that image as a normal deployment, by its digest. A function is not deployed this way within 5 minutes of its last deployment, so a tag that moves often does not deploy every push.
- **If the new image does not start**, the function stays on its current one and shows **last deploy failed**. The same image is tried three more times, after about 10, 20 and 40 minutes. After that the platform waits until the tag names another image.
- **Which images.** Public ones on Docker Hub, GitHub's and Quay's registries, and the image must name the registry: `docker.io/library/nginx`, not `nginx`; `ghcr.io/…`; `quay.io/…`. A function with **Private registry** credentials cannot follow a tag, because tags are read without a login.
- **The tag must exist.** The platform does not check it when you switch this on. If nothing happens after a push, check the spelling, and that the image can be pulled without a login.
- **Who decides what runs.** Whoever can push to the image's repository decides what your function runs, with its secrets. Switch this on only for a repository you control.
- **The tag decides the image.** While it is followed, **Deploy new version** changes everything but the image and its credentials. Switch it off to deploy an image of your choice. A script that updates the function through the API leaves `image` out: the function's image is now a digest, and the tag you created it with counts as another image.
- **A rollback switches it off**, so that the tag does not undo it. Switch it on again when the tag names an image that works: the function is then deployed with it.
- **It is billed like any deployment.** Each one starts an instance, also of a function that was idle, and that instance stops after the idle wait.

A function that was deployed by tag is deployed once more after you switch this on, even when the image is the same. Before, each start pulled the tag it was deployed by; from then on only the tag you follow decides what runs.

## Statuses

| Status | Meaning |
|---|---|
| Deploying | A new deployment is rolling out |
| Ready | One or more instances are running and serving requests. With more than one, the list shows how many |
| Idle | No instance is running. The next request starts one |
| Suspended | Stopped by you. Requests get a 503 until you resume it |
| Failed | The first deployment did not become ready, so there is nothing to serve |

## Scale to zero and cold starts

After **Stop after idle (seconds)** without a request, the instance stops and the function becomes **Idle**. The next request starts a new instance and waits for it, so that request is slower (a cold start). If the instance is not ready in about 50 seconds, the caller gets a 503 with `Retry-After` and should try again. That happens, for example, when the image is large and must be pulled first, or when the platform has no room for the instance at that moment. An instance whose image is still being pulled keeps starting for about two minutes, so a retry finds it ready once the pull is done. The platform holds only so many waiting requests for one function: when that many already wait for it to start, a further request gets the 503 at once.

If your program exits or crashes, it is started again in place. The requests it was handling fail; a request that arrives while it starts again waits for it in the same way (about 50 seconds at most, then a 502 or 503), so a short restart costs callers some latency rather than errors.

Where your location allows it, the dialog has **Keep one instance running**. It removes cold starts, but the function is then billed all the time.

## Scaling on load

A function runs one instance unless you set **Maximum instances** above 1. Then it runs more instances when it has many requests at the same time:

- **Requests per instance** is how many requests one instance is meant to handle at the same time (50 unless you change it). The function runs one instance for every so many requests in flight, up to **Maximum instances**. With 10 requests per instance and 25 requests in flight, it runs 3 instances.
- **Instances stop one at a time**, each after about a minute in which the load did not need all of them. The last instance stops only after **Stop after idle**.
- **An instance that stops may still have requests.** It gets no new request, and 3 seconds later the signal to stop (`SIGTERM`); 10 seconds after that it is ended. A request, stream or WebSocket on it that takes longer is cut. If your requests are long, finish them when the signal arrives, or keep **Maximum instances** at 1.
- **Requests per instance is a target, not a limit.** An instance is never refused a request. Set a number your server handles well.
- **Every running instance is billed**, whoever sends the requests. Anyone who can reach the URL can drive the function to its maximum.

Your instances share nothing: keep state that must survive between requests outside the function.

## Deploying a new version

**Deploy new version** (in the row's menu) changes the image, the private registry credentials, size, port, environment variables or secrets. Each change rolls out as a new **deployment**:

- The current instance keeps serving until the new one is ready, then traffic moves over.
- If the new deployment does not become ready, the function stays on its current one. The row shows **last deploy failed** and the details show the reason. The reason is one of a fixed set of sentences, never the registry's own answer.
- A function whose very first deployment failed has nothing to fall back to and shows **Failed**. Fix the cause and choose **Deploy new version**.
- One deployment runs at a time. Wait for it to finish before starting the next.

Changing only **Stop after idle**, **Keep one instance running**, **Maximum instances** or **Requests per instance** applies without a new deployment.

## Deployments and rollback

**Details and deployments** → **Deployments** lists the 10 newest deployments with their image, size and outcome. **Roll back** on an earlier deployment deploys it again, with the size, port and environment variables it had and the image it ran. The rollback appears in the list as a new deployment.

A rollback does not bring back old secrets or old registry credentials. It runs with the function's current secrets and pulls the image with the current credentials.

If an earlier deployment's image is in another registry than the stored credentials are for, its button reads **Roll back without credentials**: the credentials cannot pull that image, so the rollback removes them. That is right for a public image. If that image needs a login of its own, use **Deploy new version** and enter the image and its credentials together.

## Logs

**Logs** shows the newest 200 lines the running instance wrote to standard output and standard error. An idle function has no running instance, so it has no logs to show. Logs of stopped instances are not kept.

Every member who can view the project's resources can read the logs. Never print a secret.

## Suspend, resume and delete

- **Suspend** stops the function and keeps it stopped: requests get a 503 and do not start it.
- **Resume** lets the next request start it again.
- **Delete** stops the function and removes its deployment history. Its URL stops answering and is not given out again.

## Billing

A function is billed per minute for the CPU and memory of each instance, while at least one instance runs.

- Every running period is rounded up to whole minutes, and is at least one minute.
- The idle wait before the function stops is billed: the instance is still running.
- With **Keep one instance running**, the instance is billed until you turn it off. When the function has been idle longer than its idle wait by then, it stops within seconds, and billing ends at the moment you turned it off.
- The start of an instance that went on to serve is billed from the moment it was started.
- While a deployment replaces the instances, the larger of the two sizes is billed.
- Nothing is billed while the function is **Idle** or **Suspended**.
- A start that never becomes ready (the image cannot be pulled, the platform has no room, the program crashes at start) is stopped within about two minutes, or about three while its image is still being pulled, and bills nothing. That holds also when it is stopped sooner: for being idle, suspended or deleted.

A function is one line on the monthly bill. The minutes on it are the minutes in which at least one instance ran, and the amount is added up minute by minute at the number of instances that ran then. Multiplying the minutes by the size shown does therefore not always give the amount.

## Limits

The **New function** dialog shows your location's limits: the largest size, and how many functions a project may have. Your operator can also limit the functions, vCPUs and memory of a project; the limit counts every function at its **Maximum instances**, running or not.

## Secrets

A secret is an environment variable whose value nobody can read back in the console or through the API: not you, not other members. Use secrets for passwords, tokens and keys, and plain environment variables for everything else.

To add one, type its name and value under **Secrets** and select **Add secret**. The value field is a password field and is emptied as soon as the secret is added. After that the secret is listed by name only.

- **Replace** puts the name back in the form so that you can type a new value.
- **Remove** takes the secret away from the function.
- A name cannot be both an environment variable and a secret, and `PORT` cannot be a secret.

You find the same section in the **New function** and **Deploy new version** dialogs, and under **Details and deployments** → **Secrets**, where **Save and deploy** applies your changes. Changing secrets rolls out a new deployment. If it does not become ready, the function keeps the secrets it had.

What to know:

- **A value cannot be viewed again.** If you lose it, replace it.
- **Secrets have no history.** A rollback uses the current secrets, not the ones the earlier deployment ran with.
- **The function can print them.** Its logs are readable by every member who can view the project's resources.
- **How a secret is kept.** The portal stores it encrypted. On the platform's cluster it is a Kubernetes Secret, which is not encrypted there. Where the platform runs functions of several projects on the same machines, a break-out of the sandbox runtime on a machine could read the secrets of the functions running on that machine. Ask your operator how functions are placed if that matters to you.

## Images from your own registry

If the **New function** dialog shows **From my registry**, your functions can run the images of your project's **Container registry**. Choose a repository and a tag, or type the image as you push it: `registry.example.com/<project id>/hello:1.0`.

- **No credentials.** The platform pulls the image with a login of its own, so the dialog has no **Private registry** section for it. Only images of your own project work.
- **The image you chose stays.** The tag is replaced by the digest it names at that moment. If you push the tag again, the function goes on with the old image. To run the new one, open **Deploy new version**, choose the tag again and deploy.
- **Your images are kept for a rollback.** The platform puts a tag of its own, `proxcloud-…`, on the image of each deployment that runs or ran, so a rollback works also after your tag has moved to another image. The image counts for your registry quota as long as the deployment is listed. A failed deployment keeps nothing: its image is let go a few minutes later.
- **While the registry does not answer**, running functions go on and an idle one starts where the machine still has the image. A new deployment is refused, also one that changes only a variable.
- **Coming from a registry with a login**, the stored credentials are removed once the new deployment works. To go back to that image, use **Deploy new version** with the image and its credentials.
- **Following a tag** is not offered for these images.

## Private registry

If your image is in a registry that needs a login, give the function credentials under **Private registry**, in the **New function** dialog or under **Deploy new version**:

- **Server**: leave it empty to use the registry of the image. The field shows that registry as a hint. An image on Docker Hub uses `https://index.docker.io/v1/`. If you type it, write the host exactly as it is in the image name, including upper and lower case.
- **Username** and **Password**. An access token works as the password, and a token that can only read is the right choice.

The password field is never filled in for you. After saving, the section shows the server and the username only:

- **Replace** lets you enter new credentials. The password is needed every time, also if you change only the username, because nobody can read the stored one back.
- **Remove** takes the credentials away. **Keep** undoes Replace or Remove before you deploy.

Setting, replacing or removing credentials rolls out a new deployment. If the image cannot be pulled with them, the deployment fails with **image pull failed** and the function keeps the credentials it had.

What to know:

- **The password cannot be viewed again.** If you lose it, replace it.
- **The credentials have no history.** A rollback pulls with the current credentials.
- **The platform does not verify the credentials.** A deployment that works does not prove them: a public image can deploy also with a wrong username or password. To check your credentials, deploy an image that is really private.
- **One registry per function.** If you change the image to one in another registry, replace or remove the credentials in the same deployment. Otherwise the deployment is refused. **Replace** then leaves the server empty, so it follows the new image.

## Environment variables are visible to project managers

Members who may manage the project's resources can read the values of a function's environment variables. Other members see only the names. Put anything confidential in a secret instead.

## See also

- [Functions API](/docs/api/functions) for the routes behind this page.
- [How metering and billing work](/docs/concepts/billing-and-metering).
