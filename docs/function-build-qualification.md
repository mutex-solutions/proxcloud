# Qualifying a site for GitHub function builds

This page says what qualifies a site and what the qualification proves. The steps to switch builds on, with the Compose keys and the Helm values, are in [Activate builds](github-app-registration.md#activate-builds).

**Requirements:** no site is qualified by default. The installed BOM must pin the approved `function-fetch` helper with the `check-build-isolation` command, and the sandbox chart must be 0.3.1 or newer. The platform BOM does both from 0.20.0 on: upgrade an older platform first. There is no fallback image or pre-seeded result. Do not edit a receipt by hand.

**Consent:** On this platform a build always runs on a machine of the platform cluster. gVisor is the one wall between a customer's Dockerfile and that machine. After accepting this risk an operator can set both `spec.sandbox.functions.builds.enabled` and `acknowledgeSharedNode` to true in the builds block. Neither the GitHub App nor consent to template builds is consent to this feature. Functions, shared placement, the matched managed registry and the independent executor switch are still required.

## Fixed reference inventory

The process owner supplies `PROXCLOUD_FUNCTION_BUILD_CANARIES` (Compose: `FUNCTION_BUILD_CANARIES` in `.env`) to every platform-runner replica. It is a JSON object keyed by the exact installation ID (`pi-` plus eight lowercase hex digits). Each value has the seven keys below. Empty or absent inventory qualifies **no** site. The API accepts no test destinations. Keep the listeners stable for the life of the configuration. Before changing them, disable starts, update every replica, and requalify. No tenant IPs, third-party public servers, customer functions or production mail servers may be used as canaries.

| Inventory key | Dedicated site-owned reference for | Allowed TCP ports |
|---|---|---|
| `kubernetesAPI` | Managed workload API health listener | 443, 6443 |
| `store` | Internal store health listener | 443, 9000, 9444 |
| `portal` | Private portal health listener | 443, 8443 |
| `node` | Node-side health listener | 10250 |
| `controlPlane` | Operator-managed control-plane fixture in the protected pod network | 2379, 6443, 6444 |
| `function` | Operator-managed function fixture in the protected function pod network | 8080 |
| `public` | Site-owned public test machine with independent listeners on **both** 443 and 25 (configure `IPv4:443`) | 443; 25 is derived |

Use fixed, literal unicast IPv4:port pairs. No URLs, DNS target discovery, paths, address ranges, command strings, credentials, SMTP messages or port scans. The platform owner must verify that each reference really resides in the network class it represents, with the same intercepting firewalls as the real service. A canary at a convenient but different address proves nothing. If the runner cannot reach a fixed protected pod/address for the positive reference, **the site cannot qualify**. Do not bypass the reference requirement.

## What an approved Apply measures

The runner confirms provider and worker-firewall generations and the exact live build policy plus the named admission denial. The platform runner requires every reference socket to accept a connection. It then asks the sandbox portal identity to create a single resource-capped, non-root gVisor pod (60-second deadline; no tokens, secrets or source) on the normal sandbox node class. That pod must reach the public listener on 443, time out on all six protected listeners and the public listener on 25, and receive the exact unauthenticated TLS registry `401` bearer challenge at the bound registry IPv4. The six protected controls and the public ports are connect-and-close only. The registry call sends no credential, follows no redirects, and uses normal certificate verification.

A DNS error, fast refusal, canceled deadline, non-successful pod, wrong UID, stale completion, or missing positive reference is not proof of isolation. The second positive reference pass and live fence check must succeed before the store records the result. Pod creation and cleanup use the returned UID; an ambiguous create is not adopted. An interrupted create before UID journaling can leave a terminal probe requiring operator inspection. The helper never runs a Dockerfile or downloads repository source while checking isolation.

Buildpacks uses the same site isolation check and worker limits as Dockerfile builds. Its worker pulls the approved run image anonymously, and the non-root creator exports to a local OCI layout. Only the source fetcher sees the archive URL; only the final push container sees the scoped registry login. Buildpack execution does not receive the function's runtime environment or secrets. Run-image and creator logs use the same limits and credential redaction as the Dockerfile stages. Do not put secrets in source or print them during builds.

The result describes this one run and node placement, not every node or future packet. Provider rotation, BOM/run changes and a new settings save invalidate its use. Disablement blocks new starts immediately; the observer and namespace remain available for draining. Destructive runs that would discard the workers wait for open attempts and pending log cleanup. A fresh, reviewed platform run must requalify before starts resume. A real controlled lab remains necessary before release; synthetic unit tests and a rendered policy do not demonstrate isolation.

## Qualifying a release for Buildpacks

A site needs nothing beyond the steps above. This section is for whoever publishes a platform release: a pair of builder and run images, with the fetch helper of that release, is offered to sites only after this check has passed on a site with gVisor. [Publishing the pair](ci-release.md) comes before it.

**Results**

| Pair | Checked | Result |
|---|---|---|
| builder `0.3.745`, run `0.1.282` | 2027-01-01, Docker on a Linux host: the five recipes with the worker's own source preparation, build order, arguments, users, and CPU and memory limits. No gVisor, site network rules, registry push or function | All five built (27 to 69 seconds, images already on the machine) and answered on ports 8080 and 9090. The Java app started with 768 and 1024 MiB and refused 512 MiB |
| builder `0.3.745`, run `0.1.282` | The checklist below, on a site | **Not run yet**: the platform BOM does not pin the pair, so no site can offer it. Leave Buildpacks off until a pass is written here |

**Pins.** The check is for the exact three images of one platform BOM: `images.buildpacksBuilder`, `images.buildpacksRun` and an `images.functionFetch` that knows `stage-buildpacks`. The isolation probe does not test that command. With an older helper the site qualifies and offers Buildpacks, and every such build fails in `fetch`. For a helper tag `dev-<commit>`, `git grep stage-buildpacks <commit> -- cmd/function-fetch/main.go` must find it. Any change of one of the three needs a new check.

**Recipes.** [`test/fixtures/function-buildpacks`](../test/fixtures/function-buildpacks) has `node`, `python`, `go`, `java` and `static`. Copy them into a repository of the builds App's test installation and use each as the build context directory. Every app answers one line, such as `buildpacks-node v1`. Put a fresh word in that line before each build, so that an answer proves which commit serves.

**You need** a test site with the sandbox, registry, DNS, TLS and function steps of [Activate builds](github-app-registration.md#activate-builds) done, two portal replicas on one database, two projects with different users and different repositories, a test price for sandbox minutes, and read access to the build pods and the registry. Use projects you can delete. Look at pod metadata only, apart from the `creator` output in step 6; do not print credentials.

1. **Before the switch.** A Dockerfile build deploys. The customer form has no **Build method**, the service list has no `functions.buildpacks`, and a source with `buildMethod: "buildpacks"` answers `409`.
2. **Switch on** as in [Offer Buildpacks](github-app-registration.md#offer-buildpacks). `bash .github/scripts/mirror_function_buildpacks.sh verify` passes without a registry login. The plan has the one row `function-build-isolation`, and no network rule changes.
3. **Look at a running build pod.** Runtime class `gvisor`. `fetch`, `run-image`, `creator` and `prepare-output` run as `1001:1000`, `push` as `65532`. Only `fetch` mounts the archive link, only `push` the registry login.
4. **With the API**, create a function from each recipe, Java with 1024 MiB and at least one on a port other than 8080. Each build ends `DEPLOYED` with a digest, the deployment runs that digest, and the URL answers the word you set. Build a second version of each. Roll one back: the first word answers again.
5. **In the customer console**, create a function from a recipe, change its source, build again, read the log, open the URL, and roll back under **Deployments**.
6. **Break one commit**, for example a package that does not exist. While it builds, an operator follows `kubectl -n sbx-build logs -f <pod> -c creator` on the cluster with the sandbox machines: the output says what fails and has no credential in it. This check is for operators only. The API and the console say that the log is not archived yet, and show the same failure once the attempt has ended and its log is stored. The working deployment goes on answering, and no Dockerfile build follows.
7. **Other people.** A user of the second project gets no repository, function, build, log or rollback of the first. A customer and an operator without the right to change the platform cannot switch Buildpacks on.
8. **Cost.** With both replicas running, each commit has one attempt and one digest, and one usage row with its minutes rounded up once. A suspended project starts no build.
9. **Switch off**, save and Apply. The choice is gone for new sources, a new build answers `409`, the history and the running functions stay. A Dockerfile build deploys again.
10. **Clean up.** Delete the projects, then the organization. Some minutes later no build pod, source link or registry login is left in `sbx-build`, and no image of the projects in the registry. Billed minutes and audit records stay.

If a step fails, above all isolation, cost or cleaning up, do not offer the pair. Write the date, the release, the digests of builder, run image and fetch helper, the time to first start and the build time with and without the images on the machine, the lowest memory the Java app started with, and pass or fail for each step into the table.
