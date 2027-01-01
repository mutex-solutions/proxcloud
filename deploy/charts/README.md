# deploy/charts — Helm charts in this repository

The standalone [Ironic site chart](../../docs/ironic-packaging.md) is an opt-in preview.
The default render is empty; it is not a chart dependency, installer component or BOM pin.

Nine charts live here, each with its own release tag. Ironic is an opt-in site package that the operator installs. The
platform BOM pins three off-by-default components: [proxcloud-vault](proxcloud-vault/README.md), which a platform gets only
through the actions of the [Vault guide](../../docs/managed-vault.md),
[proxcloud-services-gateway](proxcloud-services-gateway/README.md), an opt-in S3 gateway for
the managed platform's object storage, and [proxcloud-registry](proxcloud-registry/README.md), a container registry for
`spec.registry`.

Published charts:

- **`proxcloud`** — the application chart: the ProxCloud API, the customer and operator
  consoles, a CloudNativePG `Cluster` and optionally Keycloak. No RabbitMQ is
  required or deployed by default; legacy broker resources are explicit migration
  retention only. The
  [installer](../../docs/install.md) deploys it through ArgoCD with the operators in place;
  `make deploy` installs it directly, and CI publishes it to
  `oci://ghcr.io/mutex-solutions/charts` at the release tag (see its own README).
- **`database-cluster`** — the Managed Database (DBaaS) chart: ONE chart, several engines
  (`values.engine` discriminator — postgresql / mysql / mariadb / valkey / ferretdb /
  opensearch / kafka) rendering the engine's operator CR plus a LoadBalancer Service (MetalLB address pool) and a
  NetworkPolicy, once per customer database, on the ops-built DBaaS
  cluster. ProxCloud writes an ArgoCD `Application` whose values come from
  `internal/cloud/dbaas/values.go` (`BuildValues` — the values contract's other half; see the
  chart's `Chart.yaml` header for the change discipline). Cluster-side setup lives in
  `deploy/dbaas-cluster/`. NOTE: bare defaults deliberately do not render (`engine` is
  required) — template it with one of `examples/values-<engine>.yaml`, which is exactly what
  CI does.
- **`proxcloud-platform`**: ProxCloud's own objects on the managed-services platform
  ([ADR 0009](../../docs/adr/0009-managed-services-platform-lifecycle.md)), which a platform
  run applies. One part per component of the platform BOM that ADR 0009 describes:
  `clusterctl.enabled` (components `capi` on the seed and `capi-tenant` on the workload
  cluster) renders `clusterctl init` as an ArgoCD Sync hook Job from the
  `proxcloud-clusterctl` image, pinned by digest; `platform.enabled` (component `platform`)
  renders on the workload cluster the provider service account and RBAC of
  `deploy/mgmt-cluster/` and `deploy/dbaas-cluster/` (the objects both define, once), the
  CiliumNetworkPolicy grant of the database egress fence, both tenant AppProjects, a locked
  `default` AppProject, the MetalLB pool `services` and the tenant chart repository entry
  (no credentials). Bare defaults do not render; `examples/values-<component>.yaml` do.
  `internal/platformlife/chart_test.go` pins each render and keeps the RBAC and AppProjects
  equal to the files of those two directories.
- **`proxmox-kamaji-cluster`**: one tenant Kubernetes cluster on Proxmox VE (a Kamaji hosted
  control plane, CAPMOX worker VMs, Cilium, proxmox-csi and MetalLB), applied once per cluster
  on the services cluster through an ArgoCD `Application` that ProxCloud writes
  (`internal/cloud/kamaji`). The installer also uses it for the sandbox cluster (stage 55).
  Block volumes through the CSI gateway need chart 0.1.7 or later
  ([managed-k8s.md](../../docs/managed-k8s.md)). From 0.1.11, `controlPlane.kind: kubeadm`
  renders the platform's own workload cluster of managed services instead
  ([ADR 0009](../../docs/adr/0009-managed-services-platform-lifecycle.md)): a
  `KubeadmControlPlane` on one VM with kube-vip, as installer stage 50 builds the services
  cluster, and no tenant add-ons, CSI controller or Gateway API carriers. Tenant clusters keep
  the default `kamaji`, whose output is unchanged. 0.1.12 changes kubeadm mode only: the control
  plane's kubelet gets the machine's own address as `node-ip` (it registered the kube-vip
  address), and kube-vip's lease is 60 s with a renew deadline of 40 s, so it tries a renewal
  again for 40 s before it gives up the API address. Each request is still cut at 10 s by
  kube-vip's client: a stall of about half a minute is survived, a write that takes over 10 s at
  every try is not. 0.1.13 reads a node group's `machinePlacement` (`<node>: <replicas>`), which
  the portal writes from each node's free memory, CPU and storage; a group without the key is
  split evenly as before, so an existing cluster renders the same objects until its node groups
  change. A map whose sum is not `machineCount`, or that names a node without an image, fails the
  render. 0.1.14 reads `machineHealthCheck`: with `nodeStartupTimeoutSeconds` above
  0, one `MachineHealthCheck` per node group of two or more machines replaces a worker that
  registered no Node in that time, while at most `maxUnhealthy` machines of the group (a number,
  capped at the group's count minus one) are not healthy. The default is 0: no object, and the
  same render as 0.1.13 ([managed-k8s.md](../../docs/managed-k8s.md#a-worker-that-does-not-join)).
  The same 0.1.14 reads `proxmox.network.vlan` (1 to 4094): the control plane's and every node
  group's machine template gets `networkDevices[].vlan`, which the Cluster API provider writes as
  `tag=<n>` on the NIC. Without the value the render is what 0.1.13 gave, so an existing cluster
  keeps its machine templates. The portal writes it only for a platform network with a VLAN tag
  ([managed-services.md](../../docs/managed-services.md#the-platform-network-bridge-vlan-tag-or-routed)).
  0.1.15 reads two optional keys of a node group, both for the platform cluster's upgrade run and
  both on the `MachineDeployment` only (no machine or bootstrap template changes its name):
  `kubernetesVersions` (`<node>: <version>`) gives the MachineDeployment of that node another
  Kubernetes version than the cluster's, and `deleteFirstOn` (a list of nodes) renders
  `rollout.strategy.rollingUpdate` with `maxSurge: 0` and `maxUnavailable: 1` for those nodes, so
  a machine is deleted before its replacement is cloned where a node has no room for one more.
  Without the keys the render is what 0.1.14 gave. Published.
  0.1.16 reads `nodeDeletionTimeoutSeconds` (default 1800) and renders it as
  `deletion.nodeDeletionTimeoutSeconds` of the `KubeadmControlPlane`'s machine template (kubeadm
  mode) and of every `MachineDeployment`'s: how long Cluster API keeps trying to delete the Node of
  a Machine it removes, counted from the start of the Machine's deletion. Cluster API's default of
  10 seconds left the Node of a replaced control plane machine in the cluster for good when the
  control plane has one machine (the delete falls into the gap in which the address moves). Cluster
  API puts the value on the machines in place and no machine or bootstrap template changes its
  name: no machine is replaced for it. A negative value renders nothing, which is the render of
  0.1.15 ([managed-services.md](../../docs/managed-services.md#the-platform-clusters-machines)).
  0.1.17 reads `loadBalancer` (kamaji mode only): with `secretName` it renders the cluster's load
  balancer controller next to its control plane (`templates/lb-controller.yaml`, the portal's
  `proxcloud-api` image, the admin kubeconfig and the gateway Secret) with an egress NetworkPolicy,
  and with `default: true` MetalLB serves only class `proxcloud.io/internal`. NGINX Gateway Fabric's
  Service class is never set. Without the block the render is what 0.1.16 gave, so an existing
  cluster bumped to it changes nothing ([managed-k8s.md](../../docs/managed-k8s.md)). Published from
  its tag. 0.3.3 reads a node group's `machineGPUs`: NVIDIA cards for its machines, the labels and the taint of their nodes, and
  for the cluster the device plugin. Without the key the render is what 0.3.2 gave but for the version note on the control plane's
  Deployment ([managed-k8s.md](../../docs/managed-k8s.md#gpu-node-groups-in-the-cluster-chart)).
  0.3.4 adds `registryIdentity` for tenant clusters using Kubernetes 1.35 or later. With no registry hosts configured,
  only the version annotation changes from 0.3.3 and workers are not replaced. Enabling identity changes the bootstrap
  template of supported workers so they receive the kubelet credential provider. From 0.3.5 their nodes carry one label
  `proxcloud.io/registry-identity-<hash>` for each registry host they are set up for. 0.3.4 was never published; 0.3.5 is
  (`proxmox-kamaji-cluster-v0.3.5`). 0.3.6 names the attacher, provisioner and resizer beside the services-side storage
  controller and the default kube-vip image by digest too, at the versions 0.3.5 has. A tenant cluster with that controller
  gets its pod replaced once; no machine is replaced for the digests, since the platform passes kube-vip's image itself.
  0.3.7 adds a `kubeconfig-reload` sidecar to the services-side storage controller and the autoscaler. Moving to it replaces
  those pods once. Subsequent [client certificate renewals](../../docs/managed-k8s.md#downloading-the-kubeconfig) restart
  only the containers that read the kubeconfig, not the pods or any machines.
  In kubeadm mode its default `controlPlane.kubeadm.machineCores` is 4, no longer 2. The portal passes the saved count. If you
  render the chart yourself for an existing cluster, set its current count explicitly to avoid replacing the machines.

- **`proxcloud-services-gateway`**: the opt-in S3 gateway of the managed platform, off by default; the
  platform BOM pins it for `spec.objectStore`. See [its README](proxcloud-services-gateway/README.md).
- **`proxcloud-registry`**: the container registry of the managed platform, off by default: Zot behind ProxCloud's front,
  on a volume of its own. The platform BOM pins it from 0.18.0 on (0.3.2 after `0.20.0-rc.1`), and a platform run installs it for `spec.registry`. See
  [its README](proxcloud-registry/README.md).

  Registry chart 0.3.2 changes the image of the front and of the mirror worker alone: the build of `72e78fcc`, whose sources are those
  of `main` `09eaad6e`, by digest (`proxcloud-sandbox-proxy:dev-72e78fc@sha256:19e8109f…`). A mirror copy ends when its source sends
  nothing for a minute, or less than 128 KiB a second on average after a grace of three minutes. The move from 0.3.1 restarts the single
  registry pod: pushes and pulls fail until it is back, and the old pod gives open transfers up to 20 seconds to finish. Where mirrors are on,
  their worker restarts too.

- **`proxcloud-sandbox`**: the sandbox runtime of the managed platform. `mode: shared` runs it on a
  node group `sandbox` of the platform cluster, `mode: separate` on the platform-owned sandbox cluster, where cluster
  chart 0.1.18's `addons.sandbox` installs it. It carries `deploy/sandbox-cluster`'s node-setup, telemetry, guardrail,
  agent-sandbox (a copy of the vendored file) and sandbox-proxy, with placement by mode, the RuntimeClass `gvisor`
  with `scheduling`, a CiliumNodeConfig, the portal's two identities and the admission policies that narrow them in
  shared mode. Bare defaults do not render (`proxy.address`, `proxy.domain`); `examples/values-{shared,separate}.yaml`
  do. `internal/cloud/sandbox/chart_test.go` pins both renders and keeps what it shares with `deploy/sandbox-cluster`
  equal; `test/policy` runs its policies through the API server's CEL. The platform BOM pinned 0.1.0 up to 0.12.0,
  0.2.1 in 0.13.0-rc.1, 0.2.2 from 0.13.0 to 0.14.2, 0.2.3 in 0.14.3, 0.2.4 in 0.15.0-rc.1 and 0.2.5 from
  0.15.0-rc.2 to 0.15.3 and 0.2.6 from 0.16.0-rc.1 to 0.16.1; those of 0.17.0-rc.1 to 0.18.1 pin 0.2.7.
  The BOMs of 0.19.0 and 0.19.1 pin 0.3.0. From 0.2.7 only the node setup, telemetry and template prepull pods roll.
  [Running sandboxes keep their gVisor](../../docs/managed-sandbox.md#41-sandbox-proxy).

  0.2.0 adds what serverless functions need on that cluster, behind `functions.enabled` (default `false`):
  ClusterRole `proxcloud-function-namespace` (Deployments, their scale, Secrets write-only, pod lists, logs, the
  quota; bound by the portal in each `fn-*` namespace in mode shared, part of its cluster-wide rules in mode
  separate), the `fn-` prefix in the namespace and RoleBinding policies of mode shared, two rules of the pod policy
  for `fn-*` (no mounted token, no volume), policy `proxcloud-function-objects` in both modes (the portal identity's
  Deployments, scales and Secrets only in `fn-*` tenant namespaces, Secrets only `Opaque` or
  `kubernetes.io/dockerconfigjson`), CiliumClusterwideNetworkPolicy `function-tenant-egress-internet`, and the
  proxy's function mode (`FUNCTION_DOMAIN`, `PROXCLOUD_FUNCTION_WAKE_URL`, a list of Deployments, `functions.portalCA`
  as `SSL_CERT_FILE`, `functions.wakeTokenVersion` as a pod template annotation). The proxy image is the build of
  `main` `fd0afa97`, by digest. With the value off the render is what 0.1.0 gave but for that image, node-setup's
  DaemonSet included, so a platform moved to it rolls sandbox-proxy and nothing else
  (`TestSandboxChartWithoutFunctionsIsChart010`). `examples/values-{shared,separate}-functions.yaml` render with it
  on. Published (`proxcloud-sandbox-v0.2.0`); no platform BOM pins it.

  0.2.1 lets sandbox-proxy drain when it stops: a `preStop` sleep of 5 s, `DRAIN_TIMEOUT=120s` and
  `terminationGracePeriodSeconds: 135` on the proxy's Deployment
  ([managed-sandbox.md §4.1](../../docs/managed-sandbox.md#41-sandbox-proxy)). Its proxy image is the build of `main`
  `6948c22a`, by digest, the first that reads `DRAIN_TIMEOUT` (the one 0.2.0 pins drains 20 s whatever the value).
  Published (`proxcloud-sandbox-v0.2.1`) and pinned by the platform BOM of 0.13.0-rc.1, with
  `upgradeFrom: ["0.1.0"]`.

  0.2.2 changes the proxy image and nothing else: the build of `main` `72b8c7a8`, by digest, the first that holds a
  request while a function's only instance restarts instead of answering `502` (#589;
  [managed-functions.md](../../docs/managed-functions.md)). It keeps the drain of 0.2.1. Published
  (`proxcloud-sandbox-v0.2.2`) and pinned by the platform BOM from 0.13.0, with `upgradeFrom: ["0.1.0", "0.2.1"]`:
  from 0.1.0 the move replaces sandbox-proxy and nothing else (`TestSandboxChartMoveReplacesOnlyTheProxy`), and the
  replicas of 0.1.0 it stops do not drain yet; from 0.2.1 (a platform of 0.13.0-rc.1) it changes the proxy's image
  alone (`TestSandboxChartMoveFromTheCandidateChangesOnlyTheProxyImage`), and the replicas it stops drain.

  0.2.3 lets image adoption read the prepull pods in mode shared: a Role `proxcloud-sandbox-prepull` in the release
  namespace (`list` on `pods`, nothing else) and its RoleBinding to the portal's identity `proxcloud-sandbox`
  ([managed-sandbox.md §6.3](../../docs/managed-sandbox.md#63-built-in-images-and-adoption)). Under 0.2.2 and older
  that identity holds no pod read outside the `sb-*` and `fn-*` namespaces in mode shared, so the cluster refused the
  job `sandboxTemplateAdopt` and no template followed a new image. Two documents more in mode shared and no document
  changed, so the move from 0.2.2 restarts nothing; the render of mode separate, whose cluster-wide rules hold the pod
  read, is that of 0.2.2 (`TestSandboxChartPrepullRead`, `TestAdoptionOnASharedCluster`). Published
  (`proxcloud-sandbox-v0.2.3`, tagged on `release/v0.14`) and pinned by the platform BOM of 0.14.3, with
  `upgradeFrom: ["0.1.0", "0.2.1", "0.2.2"]`: from 0.2.2, the pin of every release from 0.13.0 to 0.14.2, the move adds
  those two objects in mode shared and changes nothing in mode separate
  (the two charts as published, `TestSandboxChartMoveFromTheReleaseAddsOnlyThePrepullRead` on `release/v0.14`); from 0.1.0 and 0.2.1 it
  also replaces sandbox-proxy, as the move to 0.2.2 did.

  0.2.4 changes the runtime image and nothing else: the build of `main` `e039f984`, by digest
  (`dev-e039f98@sha256:dc04231a…`), the first chart pin whose `sandbox-init` kills a command at its exec timeout (#674;
  [managed-sandbox.md §3.1](../../docs/managed-sandbox.md#31-the-native-api)). 0.2.3 and older pin the build of
  `d26edd2e`, which lacks that mode, so on their nodes a timed-out command goes on running. The render of every mode is
  that of 0.2.3 but for the image line of node-setup's init container `sandbox-runtime`: the move from 0.2.3 rolls the
  DaemonSet `node-setup` one node at a time (`maxUnavailable: 1`): each node's setup and guard run again with the
  same script and the same containerd config, so containerd is not restarted (not run on a cluster). Sandboxes that already ran a command keep the answer of the old runtime until
  they end, and back to 0.2.3 each sandbox that had the mode answers its next command `503` once
  ([managed-sandbox.md §3.1](../../docs/managed-sandbox.md#31-the-native-api)). Published on 2026-12-10 from the tag
  `proxcloud-sandbox-v0.2.4` on `main` (`0b7d1b2c`, the `helm` run 48527572734; digest
  `sha256:66e36fa6968c77a0be743b3b09a9674f3656417581434f2066945ee819d71f4b`), and pinned by the platform BOM of
  0.15.0-rc.1 (#848) with that digest and `upgradeFrom: ["0.1.0", "0.2.1", "0.2.2", "0.2.3"]`: from 0.2.3 the move
  changes node-setup's runtime image alone, from 0.2.2 it also adds the prepull Role and RoleBinding of 0.2.3; from
  0.1.0 and 0.2.1 it also replaces sandbox-proxy as 0.2.2 did.

  0.2.5 changes the proxy image and the runtime image and nothing else: the builds of `main` `a87bff35`, by digest
  (`proxcloud-sandbox-proxy:dev-a87bff3@sha256:d2d51b4d…`, `proxcloud-sandbox-runtime:dev-a87bff3@sha256:f6c63b30…`),
  built with Go 1.27.5 and, for the proxy, `golang.org/x/net` v0.64.0 (GO-2026-7051, GO-2026-7052; 0.2.4 pins builds
  of Go 1.27.4 and x/net v0.63.0). Each build's scan before push found no blocking HIGH or CRITICAL, and the tags and
  digests were read back from GHCR. The render of every mode is that of 0.2.4 but for those two image lines, so the move
  from 0.2.4 replaces sandbox-proxy one replica at a time (with the drain of 0.2.1) and rolls node-setup one node at a
  time with the same script and containerd config
  ([managed-sandbox.md §4.1](../../docs/managed-sandbox.md#41-sandbox-proxy)). Published on 2026-12-11 from the tag
  `proxcloud-sandbox-v0.2.5` on `main` (`32ad1ca5`, the `helm` run 48684892355; digest
  `sha256:02e6d58d3941e71fc40050a81f0f810ec5292bbf6d4d0c5dc7d8a46471293b81`), and pinned by the platform BOMs of
  0.15.0-rc.2 to 0.15.3 with that digest and `upgradeFrom: ["0.1.0", "0.2.1", "0.2.2", "0.2.3", "0.2.4"]`: from
  0.2.2, 0.2.3 and 0.2.4 the move changes node-setup's runtime image and sandbox-proxy's image alone, and from 0.2.2 it
  also adds the prepull Role and RoleBinding of 0.2.3 (`TestSandboxChartMoveFrom022To024ChangesOnlyTheImages`); from
  0.1.0 it also gives the proxy its drain, as 0.2.1 did.

  0.2.6 changes the CiliumNetworkPolicy `sandbox-warming-deny-all` and nothing else: empty `ingress: []` / `egress: []`
  lists Cilium rejects ("rule must have at least one of Ingress, IngressDeny, Egress, EgressDeny", leaving the policy
  `VALID False` and the warming pods un-fenced, #857) become one empty rule per direction (`[{}]`), which selects the
  warming pods into default-deny and admits no pod-network traffic. No image, script, mount or other object moved.
  Published from the tag `proxcloud-sandbox-v0.2.6`
  (`sha256:159131c6acf9e533e7ce28a246ee189efae63530d45bf34ef98e0edfe23f928a`), and pinned by the platform BOMs of
  0.16.0-rc.1 to 0.16.1 with that digest and `upgradeFrom: ["0.1.0", "0.2.1", "0.2.2", "0.2.3", "0.2.4", "0.2.5"]`: from 0.2.5 the move
  updates the policy in place and restarts no pod; from 0.2.2 to 0.2.4 it also changes the images as above.

  0.2.7 changes the proxy image and nothing else: the build of `main` `29fc9e89`, by digest. While the portal restarts, what
  stands in front of it answers 404; the older proxies took that for the portal's answer and called a paused sandbox or a
  function without an instance "not found" for ten seconds. This one answers `503` with `Retry-After` and asks again
  ([managed-sandbox.md §4.4](../../docs/managed-sandbox.md#44-wake-and-the-tokens-a-tenant-needs)). The move from 0.2.6
  replaces sandbox-proxy one replica at a time, with its drain (`TestSandboxChartMoveFrom025Through027`).
  The platform BOMs of 0.17.0-rc.1 to 0.18.1 pin it, with `upgradeFrom` as 0.2.6 has it and 0.2.6.

  Sandbox chart 0.3.0 adds the `sbx-build` namespace behind `builds.enabled` (default `false`), in either placement
  and independent of `functions.enabled`. Set `builds.registryAddress` to the registry front's IPv4 address. Builds
  can reach DNS, the registry front and public IPv4 destinations except port 25 and the ranges in `guardrail.extraDeny`;
  include any routed platform and management ranges there. Imports can reach only DNS and the registry front.
  The registry's HTTPS listener is the only exception to those address exclusions. An optional digest-pinned
  `builds.importWorkerImage` sets the worker image reference, not a credential. The chart does not start a worker
  or enable builds or imports in the portal. With the value off, only the chart version label changes from 0.2.8.

  **Existing separate sites: leave `builds.enabled` off.** The chart does not migrate their tenant permissions.
  To opt in on a new separate site, enable builds at first install and use a portal that supports scoped tenant RBAC.
  Set `config.sandbox.scopedTenantRBAC: true` on its sandbox provider before serving workloads. Keep builds enabled
  on a separate site installed this way; turning them off removes the build namespace and scoped tenant permissions.
  Helm needs cluster access to verify that build RBAC is already installed when upgrading such a release.

  Sandbox chart 0.3.1 adds one rule: with `builds.enabled` and `functions.builds.enabled`, the policy `build-egress` of the
  build namespace refuses all traffic to the build pods. Published; no release pins it.

  Sandbox chart 0.3.2 changes the runtime image and agent-sandbox. The runtime is the build of `main` `a77da904`, by digest
  (`proxcloud-sandbox-runtime:dev-a77da90@sha256:81c78fc1…`). Its Alpine packages have the fixes of busybox that the build in
  0.2.5 to 0.3.1 lacks (CVE-2026-38754 and CVE-2026-124747, both high); the sandbox programs in it do the same as before.
  agent-sandbox moves from v1.0.9 to v1.0.13, the last one before the controller labels running pods. The move
  from 0.3.0 or 0.3.1 replaces the `node-setup` pods, one sandbox machine at a time, and the controller's pod. It restarts no other pod: not
  sandbox-proxy, not the telemetry, not the template prepull, and not containerd (`TestSandboxChartMoveFrom030`). Running sandboxes
  and function instances stay. From 0.2.7 and older the move also makes the changes of 0.3.0. The platform BOM of
  0.20.0-rc.1 pins 0.3.2.

  Sandbox chart 0.3.3 refuses tenant and build pods that tolerate the taint of the system nodes, and changes the runtime and proxy
  images: the builds of `72e78fcc`, whose sources are those of `main` `09eaad6e`, by digest
  (`proxcloud-sandbox-runtime:dev-72e78fc@sha256:377d0b0c…`, `proxcloud-sandbox-proxy:dev-72e78fc@sha256:19e8109f…`). A command run
  with `EXEC` no longer sees the sandbox's access token and the cluster's address. The proxy answers `431` to request headers above
  64 KiB and closes a connection that has had no request for two minutes. The move from 0.3.2 replaces the `node-setup` pods, one
  sandbox machine at a time, and the replicas of sandbox-proxy, one at a time with the drain of 0.2.1; from 0.3.0 and 0.3.1 the
  agent-sandbox controller too (`TestSandboxChartMoveFrom030`). No other pod restarts, and running sandboxes and function instances
  stay. The platform BOM pins it after `0.20.0-rc.1`.

  The sandbox 0.3.4 source chart adds a separate two-replica HTTPS proxy for `functions.publicEdge` on shared sites.
  The platform BOM must pin a published chart that includes the `images.publicProxy` digest. Sites on 0.3.3 cannot enable the edge.
  With the edge off, `TestSandboxChartMoveFrom033WithPublicEdgeOff` compares the full render against published
  0.3.3 in both placements, with functions and builds independently on and off. Only the `published` check against
  both OCI digests qualifies the move, not the source comparison. It also enables the edge without overriding the
  proxy image and checks that the private proxy is unchanged. See the [function domain drill](../../test/lab/function-domains.md).

  0.1.18 of `proxmox-kamaji-cluster` reads three optional keys of a node group: `pool` (its Proxmox pool instead of
  `proxmox.pool`), `addresses` (its own ranges: an `InClusterIPPool` `<release>-<group>` with the network's prefix and
  gateway, and `net0` on it with `defaultIPv4: false`) and `dnsServers` (on `net0`), each part of the group's machine
  template; and `addons.sandbox` (the sandbox chart in mode separate, through CAAPH). Without them the render is what
  0.1.17 gave.

  0.1.19 starts the load balancer controller with `--watch=true`: it watches the cluster's Services, Nodes and the TLS
  Secrets its Services name, and sends a change within seconds where it polled every ten
  ([managed-k8s.md](../../docs/managed-k8s.md)). One argument of one container is the whole change: no value, no RBAC
  and no NetworkPolicy rule is new, and a cluster without `loadBalancer.secretName` renders what 0.1.18 gave. The
  controller image must be the one of a portal that has the flag (v0.11.1 or later); an older image does not start
  with it. Published.

  0.1.20 lets the sandbox cluster of placement `separate` start: `ciliumOperatorTolerations` and
  `ciliumOperatorNodeSelector` (where Cilium's operator may run) and `proxmox.metallb.controllerNodeSelector` and
  `proxmox.metallb.controllerTolerations` (where MetalLB's controller may run). All are empty for a tenant cluster,
  whose render is then what 0.1.19 gave. Published.

  0.1.21 syncs the eleven Gateway API schema carrier Secrets (rendered only with NGINX Gateway Fabric) with
  server-side apply, `Prune=false,ServerSideApply=true` on those Secrets alone, and stores the schema in `data`
  instead of `stringData` (#824; [managed-k8s-gateway-api.md](../../docs/managed-k8s-gateway-api.md)). The HTTPRoute
  schema is larger than the 256 KiB a client-side apply can record in its annotation, so a tenant cluster with the
  controller on stayed OutOfSync. The decoded schema bytes are unchanged; a cluster without Gateway Fabric renders
  what 0.1.20 gave. Published on 2026-12-10 from the tag `proxmox-kamaji-cluster-v0.1.21` on `main` (`58ec323d`, the
  `helm` run 48527573136; digest `sha256:0ff5d7e9efc2b84b5949d84397d2f8f75d5724ba561279532e3b7c77d550ebac`), and
  pinned by the platform BOMs of 0.15.0-rc.1 to 0.16.1 for new tenant clusters and a new `pc-sandbox` (`tenantCharts.kubernetes`, a
  record-only row of the upgrade plan: an existing cluster, `pc-sandbox` included, keeps the chart it was built with).

  0.2.0 lets node groups grow and shrink. A group with `autoscale: true`, `machineCountMin` and `machineCountMax` gets
  MachineDeployments without `spec.replicas` and with the autoscaler's annotations (limits per node, and what a new
  machine looks like), and `templates/autoscaler.yaml` renders the upstream cluster autoscaler next to the cluster's
  Cluster API objects: a Deployment, a ServiceAccount, a Role without `delete`, and on a cluster that serves
  `cilium.io/v2` a CiliumNetworkPolicy.
  - **The replica count is Cluster API's to keep.** Its webhook fills a missing `spec.replicas` with the live count, so
    neither switching a group on nor a later sync changes it. It cuts a count above a lowered maximum at once: a
    node's share in `machinePlacementMax` must never be below the machines that run there.
  - **The image follows the cluster's Kubernetes minor** (`autoscaler.images`); a minor that is not in the map gets
    `v<minor>.0`. A new minor goes into the map with its node image in `test/autoscaler`.
  - **Once rendered it stays** (`autoscaler.enabled`), and fixed groups then carry minimum = maximum: only a start of
    the autoscaler frees a node whose removal it did not finish. `autoscaler.paused` sets it to 0 replicas.
  - `kamajiControlPlane.resources` gives the hosted control plane's containers requests. No autoscaler removes the
    machine of such a pod. Setting it replaces the control plane's pods once.
  - **It adds nothing while no node is Ready** (`scale-up-from-zero` off) and does not remove a machine whose node stopped
    answering (`scale-down-unready-enabled` off); `values.yaml` has the reasons.

  0.2.0 also makes requests that fail while a hosted control plane is updated rare. Every API server gets
  `--shutdown-delay-duration=10s`: told to stop, it serves for 10 seconds more while the load balancer takes it out. That
  is not zero: under load, 2 of 6,553 requests failed in an update whose old pods had the flag, and a request on a
  connection that was already open can be answered `503` while its API server stops. A client must try again.
  The control plane provider hands `apiServer.extraArgs` to Kamaji whole and Kamaji adds the list to its own arguments,
  so the chart renders one list, the flag before the sign-in arguments. More than one replica also gets a soft spread
  over the machines, counted per pod template, and a PodDisruptionBudget with `maxUnavailable: 1`.

  0.2.0 also replaces a dead tunnel to the workers after about 80 seconds (some seconds more with three API servers). The API server reaches kubelets,
  webhooks and the metrics API through a connection that the konnectivity agent on each worker opens to the konnectivity
  server. When it dies without a reset, only the agent can replace it, and by default it checks once an hour. The chart
  gives the agent and the server `--keepalive-time=60s`, and the agent `--sync-forever=true`: it goes on looking for API
  servers, so new ones have a tunnel before the old ones stop. Kamaji adds `konnectivity.server.extraArgs` and
  `konnectivity.agent.extraArgs` to its own arguments, so the chart renders nothing else but the server's port, which
  the provider's CRD requires. From 26.12.4-edge Kamaji gives the agent the same 60s by itself. Keep the agent's
  value well above 30s: the server closes the connection of an agent that asks more often (`too_many_pings`).

  **What the chart restarts on an existing cluster that takes 0.2.0:** the pods of its hosted control plane, once. Each holds the
  API server, the controller manager, the scheduler and the konnectivity server. Kamaji starts as many new pods as there
  are replicas and stops the old ones when the new ones are Ready. The old ones do not have the delay yet, so requests
  can fail for some seconds in this one update; `kubectl logs` and `exec` break until the agents have reconnected. Where
  the arguments are already on the control plane, one replica restarts nothing. The konnectivity agents in the
  customer cluster are replaced too, one worker at a time and about half a minute each, unless they have both arguments
  already: a platform upgrade that replaced the cluster's API servers wrote them, and Kamaji sets the keepalive from
  26.12.4-edge. With the same values the rest of the
  render is byte for byte what 0.1.19 and 0.1.21 gave (`TestChartWithoutAutoscalingIsThePublishedChart`): no machine,
  other add-on, workload or CSI controller is replaced. The platform's own cluster (kubeadm) renders the same bytes as a whole.

  **The portal's platform update can restart one pod more:** the load balancer controller's. It moves a cluster to the
  chart and, where that controller is the one of an earlier portal release, also to the portal's image
  (`SetChartVersion`). For that moment a change to a Service of type LoadBalancer waits; served addresses keep answering.
  `internal/cloud/kamaji/chart_autoscaler_test.go` pins the render; `test/autoscaler` runs it every night against the
  real Cluster API core and each image of the map in kind (`.github/workflows/autoscaler.yml`).

  0.2.1 gives the hosted control plane the time that kubeadm gives one (`spec.deployment.probes` and
  `spec.apiServer.probes` of the `KamajiControlPlane`). Kamaji kills a container that is not live 30 seconds after its
  start, and one whose answer takes longer than a second three times in a row. On a machine whose cores are busy, as when
  an update starts a second set of API servers beside the first, the API servers then restarted in a loop, and each start
  costs more than a running one.

  | Check | Kamaji | From 0.2.1 |
  |---|---|---|
  | Startup | 3 failures, 1 s an answer: 30 s | after 10 s, 24 failures, 15 s an answer: 240 s |
  | Liveness | 3 failures, 1 s an answer | after 10 s, 8 failures, 15 s an answer |
  | Readiness | every 10 s, 3 failures, 1 s an answer | 15 s an answer; the API server is asked every second |

  - **The controller manager and the scheduler have the same times**, as with kubeadm. Kamaji gives them the same short
    ones, they are in the API server's pod, and the pod is Ready only when all of them are.
  - **An API server that is only slow stays in the Service.** On a test site with a busy machine three answers slower than a second took the one API
    server of a cluster out of it for 24 seconds while it served. One that refuses the connection is marked not Ready after about 3 seconds, where it was up to 30; the load
    balancer follows after that.
  - **One that hangs is noticed later**: not Ready after three answers of 15 seconds, and restarted after eight, about two minutes.
  - **Older platforms take the chart too.** Every platform BOM names version v0.22.0 of the control plane provider, which passes the
    times on. v0.21.0 dropped them unless each component had times of its own.
  - **What it restarts:** the pods of a hosted control plane, once, when a cluster takes the chart. A cluster that comes from a
    chart below 0.2.0 has that one restart in any case, and with it what 0.2.0 changes (above). From 0.2.0 to 0.2.1 with the
    same values no machine and no add-on changes. The portal's platform update can also move the load balancer
    controller's image (above). The platform's own cluster (kubeadm) renders the same bytes.

  0.2.2 is published (`proxmox-kamaji-cluster-v0.2.2`), and no release pins it. It gives each container of a hosted control plane a
  CPU request. When a cluster moved to it from 0.2.1, the starting pods requested CPU and the serving ones did not, and on three of
  seven test sites its API failed for 10 to 56 seconds ([more](../../docs/managed-k8s.md#cpu-of-a-hosted-control-plane)). 0.3.0
  and every chart after it have the request too. The request is the default of `kamajiControlPlane.resources`: 30m for the
  API server, 10m for the controller manager, 5m each for the scheduler and the konnectivity server (a new key, `konnectivity`). Kamaji
  requests nothing, and a pod without a request is the first to wait on a busy machine. The portal's own requests, where the machines
  autoscale, are laid over it and are larger.
  - **The numbers are small on purpose:** 50m in all, so that on usual machines memory runs out before a pod stays Pending
    ([the calculation](../../docs/managed-k8s.md#cpu-of-a-hosted-control-plane)). All four containers have one: in a pod where some
    request CPU, one that does not gets almost nothing when they compete.
  - **The etcd beside them must request CPU too**, or it is served last. A platform run gives it 50m from the first BOM that pins a chart with
    the request, that of 0.18.0 (`etcdValues` in `internal/platformlife`), and the installer gives it to a new etcd. The installer leaves an etcd that is
    there as it is, with one member or three: [give that one a request by hand](../../docs/install.md#a-cpu-request-for-an-etcd-that-runs)
    before a cluster takes 0.2.2 or later. To keep the clusters below 0.2.2 is not enough there: the next `make install` moves the
    installer's own sandbox cluster to the chart of the checkout.
  - **What it restarts:** the pods of a hosted control plane, once, when a cluster takes the chart, with the failure above. No machine and no add-on
    changes. The platform's own cluster (kubeadm) renders the same bytes.

  0.3.0 can name the nodes that answer for the addresses of a customer cluster's own MetalLB: `proxmox.metallb.nodeSelectors`, a
  list of label selectors, goes into the cluster's `L2Advertisement` (#1206). The portal writes it when the cluster's owner
  chose that only fixed node groups answer. Empty, the default, it renders what 0.2.2 rendered, so a move from
  0.2.2 restarts nothing by itself. A move from 0.2.1 or from an older one replaces the
  control plane's pods, with the failure described under 0.2.2. It is published (`proxmox-kamaji-cluster-v0.3.0`), and no release pins it.

  0.3.1 goes with the order in which the portal moves clusters, because the move to the CPU requests of 0.2.2 cut the API of
  customer clusters for 10 to 56 seconds on three of seven test sites. The pods that start request CPU, those that serve do not yet, and
  the kernel then gives those that serve almost nothing.
  - **The Deployment of the control plane carries the chart's version** (annotation `proxcloud.io/cluster-chart`, not on the pods). The portal sees by it that
    Kamaji has got the new chart, and then moves the next cluster.
  - **A single replica has a spread that counts its old pod:** for the new one the scheduler prefers another machine. It is a preference
    (`ScheduleAnyway`): with one machine, or when the others are full, it starts beside the old one. Several replicas keep the spread of 0.2.0.
  - **The chart alone does not protect other clusters** on the same machine that request nothing: move clusters one after the other, also from 0.2.2 and
    0.3.0. The portal does ([how](../../docs/managed-k8s.md#cpu-of-a-hosted-control-plane)); with a portal before v0.18.0, bump one cluster, wait until it is
    Ready, then the next.
  - **What it restarts:** the one pod of a hosted control plane with a single replica, once. With several replicas nothing coming from 0.2.2 or 0.3.0, and
    from an older chart what those restart. No machine and no add-on changes. The platform's own
    cluster (kubeadm) renders the same bytes.

  It is published (`proxmox-kamaji-cluster-v0.3.1`), and no release pins it: 0.3.2 took its place. On test sites clusters moved to it one after the
  other, the one with a single API server first, in six rounds: that cluster answered all the time in five and was away for 5.8 seconds in one, and
  the one with three was away for up to 14.5 seconds ([all measurements](../../docs/managed-k8s.md#cpu-of-a-hosted-control-plane)).

  0.3.2 is a data loss fix. Every chart before it installs proxmox-csi v0.22.0 (chart 0.5.15) in a customer cluster, whose node plugin can format a
  volume that holds data when it was attached a moment ago and cannot be read yet
  ([what to do](../../docs/managed-k8s.md#a-storage-driver-that-can-format-a-disk)).
  - **proxmox-csi 0.5.16**, driver v0.22.1, with the controller on the services cluster (`csiController.images.controller`) at the same version, by digest. Not
    0.5.17 (v0.23.0), which the platform's own cluster runs: it reads a store by a call the portal's CSI gateway refuses.
  - **cert-manager v1.20.5** (was v1.20.2) for a cluster with that add-on: CVE-2026-62290, and it no longer trusts the root certificates "emSign ECC Root
    CA - G3" and "AAA Certificate Services". The cluster's `edit` role loses `create` on ACME Challenges, and `create`, `patch` and `update` on Orders.
  - **Everything else renders as in 0.3.1**, and the platform's own cluster (kubeadm) the same bytes.
  - **What it restarts, from 0.3.1:** the driver's node pod, one node after the other, and its controller, once with a gap in which no volume is attached,
    detached, made or resized; cert-manager's three pods where the cluster has it. Mounted volumes stay mounted. The API servers go on: only the
    version on their Deployment changes. **From 0.2.1** also the pods of the hosted control plane, once, for the CPU request of 0.2.2, one cluster after
    the other as with 0.3.1. No machine is replaced, from any published chart. The portal's platform update can also move the load balancer
    controller's image (above).

  For new tenant clusters and a new `pc-sandbox`, 0.18.0 pins 0.3.2, 0.19.0 pins 0.3.3 and 0.20.0-rc.1 pins 0.3.5. The platform cluster is on 0.2.1 up to
  0.19.1 and on 0.3.5 in 0.20.0-rc.1: both render the same objects for it. On two
  test sites volumes went from worker to worker 24 times each with the new storage driver: none was formatted, and every checksum was right.

  0.6.2 of `database-cluster` annotates the pods of a database that has one instance, or whose operator makes no
  disruption budget (MySQL and OpenSearch, at every size), with `cluster-autoscaler.kubernetes.io/safe-to-evict:
  "false"`: an autoscaled node group keeps their machine while it is reachable. Valkey is left out, its CRD has no field
  for pod annotations: an autoscaler may move a Valkey of one instance. An existing database gets it with its next chart
  update; the update restarts the pods of a MariaDB or Kafka of one instance, of every MySQL and OpenSearch and of the
  HAProxy of every MariaDB, and not those of PostgreSQL and FerretDB, whose operator annotates running pods.

  0.6.2 also has four changes for databases with several instances:
  - **PostgreSQL and FerretDB with three instances confirm a write once a replica has it** (`postgresql.synchronous` on
    the `Cluster`: `any`, 1, `preferred`). A failover then loses no confirmed write while both replicas follow. Each write
    waits for a replica: for one client on a test cluster the median went from 2.0 to 4.1 ms to 4.2 to 7.8 ms. A running
    database takes it with a reload. Two instances are unchanged. See
    [what a failover can lose](../../docs/managed-dbaas.md#what-a-failover-can-lose).
  - **PostgreSQL and FerretDB restart through a switchover** (`primaryUpdateMethod: switchover`): the replicas are
    updated first, then the old primary shuts down and an updated replica takes over. Nobody can write from that shutdown
    until the takeover, 7.5 to 14 seconds in a test; before 0.6.2 nobody could until the primary itself was back. Turning
    backups on is the exception: that restarts the primary in place. Setting the field restarts nothing. The operator
    then refuses a new image and new PostgreSQL parameters in one update.
  - **`scheduling.antiAffinity`: `required` (the default, the render of 0.6.1) or `preferred`.** With `preferred` instances
    share a machine or a node when there is no other, for a site with fewer than three; they stop together with it.
    Changing it or `scheduling.zoneKey` on a running database replaces its instances one after the other.
  - **MariaDB's `app` no longer writes on a read-only server.** Its global grant lists every privilege but `READ ONLY
    ADMIN`, and on 10.6 also not `SUPER`, which contains it there. During a switchover such writes landed on the old
    primary and were lost. The grant is the same with one instance. With several, the proxies are replaced after the
    grant (sync wave 2), which ends the connections that still hold the old privileges. An empty ConfigMap in wave 3,
    `<id>-haproxy-replaced`, makes ArgoCD wait for them before the sync succeeds. The portal reads that.

  0.6.3 of `database-cluster` turns TCP keepalive on: a silent connection of which one side is gone ends after 90 seconds.
  PostgreSQL and FerretDB take it with a reload. The HAProxy of a MariaDB is replaced, as by every chart update. See
  [silent connections](../../docs/managed-dbaas.md#silent-connections).

  0.6.4 of `database-cluster` lets the backup schedule of a MariaDB change: its backup object has the schedule and the
  store in its name, because the operator refuses another one on an existing object. A MariaDB with backups takes one full
  backup with the chart update. See [backups](../../docs/managed-dbaas.md#the-backups-of-a-mariadb-database).

  0.6.3 and 0.6.4 are published and pinned by no release: the platform BOM of 0.18.0 pins 0.7.3. 0.6.4 also limits the log that the primary of a PostgreSQL or FerretDB database with several instances and backups keeps for
  one that does not read it, to a quarter of the disk (`max_slot_wal_keep_size`). A running database takes it with a reload. See
  [when the disk is full](../../docs/managed-dbaas.md#when-the-disk-is-full). It also lets the volumes of a MySQL database
  grow with its storage (`enableVolumeExpansion`). See [a larger disk for mysql](../../docs/managed-dbaas.md#a-larger-disk-for-mysql).

  0.7.0 of `database-cluster` makes MariaDB ready to be sold; every other engine renders what 0.6.4 did. A MariaDB gets limits for
  the copies its backups make on a machine's disk (`mariadb.stagingGi`), users and a proxy that `max_connections` alone limits,
  a buffer pool of half its memory, the upgrade of its system tables, and newer images pinned by digest. A restore goes to a
  machine that has room for the database, and the backup jobs take `scheduling.tolerations`. With several instances
  and backups its binary logs expire, and a replica that cannot follow is made again. The chart update restarts a MariaDB,
  replaces its proxies, and takes one full backup where it has backups. One with several instances needs 0.6.2, 0.6.3 or 0.6.4 fully applied
  and every instance ready before. See
  [a MariaDB database from chart 0.7.0](../../docs/managed-dbaas.md#a-mariadb-database-from-chart-070). No release pins 0.7.0.

  0.7.1 of `database-cluster` lets the backup jobs of a MariaDB, and with them the repair of a replica, run on a machine whose memory
  databases have taken. They asked for 128 MiB there and waited for ever. A backup no longer stops the replica that it reads. From 0.7.0 the update restarts no instance; the proxies are replaced, as by
  every chart update. No release pins 0.7.1.

  0.7.2 of `database-cluster` sets `sync_binlog=1` for a MariaDB of several instances: a commit is answered once the binary log is on the disk.
  Up to 0.7.1 a power cut of the primary's machine could take the last answered commit, and replicas could miss later writes without an
  error. The update restarts the instances, the replicas first, and repairs no replica that lacks rows already:
  [look before you move one](../../docs/managed-dbaas.md#a-mariadb-whose-replicas-lack-rows).

  0.7.3 of `database-cluster` has each proxy of a MariaDB ask for 100m CPU and 64 MiB of memory (`mariadb.haproxy.resources`), where it asked for
  250m and 1 GiB. After the loss of a machine a proxy could take the room of a replica on another one, and the replica waited for ever. A proxy
  may take 2 CPUs and 3 GiB ([what it takes](../../docs/managed-dbaas.md#a-mariadb-database-from-chart-070)). `mariadb.haproxy.cpu` and
  `mariadb.haproxy.memoryGi` still are the request and the limit where you set them. Take them out to get the new figures, also when you copied
  them from the example file, which had `250m` and `1`. The two proxies of a database go to two machines where both have room, and
  they leave a lost machine after 30 seconds, not after 300; so does the frontend of a FerretDB. A toleration for
  `node.kubernetes.io/not-ready` or `node.kubernetes.io/unreachable` that you set in `scheduling.tolerations` stands instead
  ([how long a database is away](../../docs/managed-dbaas.md#when-a-database-machine-is-lost-mariadb)). From 0.7.2 the update restarts no
  instance; the proxies are replaced, as by every chart update, and the frontend of a FerretDB is replaced too, which closes open
  connections. The other engines render what 0.7.2 did. A replica that waits already is not freed by the update of its own database:
  [what to do](../../docs/managed-dbaas.md#a-mariadb-replica-that-waits-for-room).

## Publishing

`.github/workflows/helm.yml` gives each chart its own tag-driven release, because their
lifecycles are independent (a customer database pins a chart version; the app releases on its
own cadence). The OCI repository is `oci://ghcr.io/mutex-solutions/charts`.

| chart | release tag | version source |
|---|---|---|
| `proxcloud` (app) | `vX.Y.Z` (shared with the image tags) | the tag |
| `database-cluster` | `database-cluster-vX.Y.Z` | `Chart.yaml` — the tag must match or the job fails |
| `proxmox-kamaji-cluster` | `proxmox-kamaji-cluster-vX.Y.Z` | `Chart.yaml` — the tag must match or the job fails |
| `proxcloud-platform` | `proxcloud-platform-vX.Y.Z` | `Chart.yaml` — the tag must match or the job fails |
| `proxcloud-sandbox` | `proxcloud-sandbox-vX.Y.Z` | `Chart.yaml` — the tag must match or the job fails |
| `proxcloud-services-gateway` | `proxcloud-services-gateway-vX.Y.Z` | `Chart.yaml` — the tag must match or the job fails |
| `proxcloud-registry` | `proxcloud-registry-vX.Y.Z` | `Chart.yaml` — the tag must match or the job fails, and so does an image without a digest |
| `proxcloud-vault` (opt-in) | `proxcloud-vault-vX.Y.Z` | `Chart.yaml` — the tag must match or the job fails |
| `proxcloud-ironic` (opt-in) | `proxcloud-ironic-vX.Y.Z` | `Chart.yaml` — the tag must match or the job fails |

The [`release-tags` ruleset](../../docs/ci-release.md#intended-controls-and-the-current-settings) covers every prefix above,
so no published tag can be moved or deleted.
Use the chart's `version`, not `appVersion`, on a commit merged into `main` or `release/vX.Y`.
Publishing either chart enables it at no site. The platform BOM pins Vault `0.5.2`. Ironic `0.1.1`
(`sha256:e27b43964dd38e61f361f59dddccf2261dd15cdb9d1f64ef691c1719e25a3e72`) is in no BOM: the operator installs it.

The app chart/BOM selects the stable release `v0.19.1` (after the first stable
`v0.4.0`); its tag publishes the app chart and images. Local
rendering and a source pin are not proof that pull URLs exist. Use the
source-build path until the required release images and chart are verified
pullable; see [release readiness](../../docs/release-readiness.md).

For `database-cluster`, `proxmox-kamaji-cluster` and `proxcloud-platform`, bump `version:` in `Chart.yaml`
in the PR that changes the chart, merge, then have a maintainer deliberately cut
the matching tag on the merged commit: a commit that is neither on `main` nor on a release branch is refused. The current source versions are database `0.8.2`, Kubernetes `0.3.7`, platform
`0.1.12`, sandbox `0.3.4`, services gateway `0.5.5`, registry `0.3.2`, Vault `0.5.2` and Ironic `0.1.2`.
Sandbox `0.3.4` adds an opt-in public function edge behind `functions.publicEdge`. With the edge off, the chart renders
exactly what `0.3.3` did. Sandbox `0.3.3` refuses tenant and build pods that tolerate the taint of the system nodes, and has newer runtime and proxy images. Ironic `0.1.2` can open its agent and media ports to new Proxmox servers (`networks.hosts`, empty by default); `0.1.1` no longer switches a machine back to its recorded power state. Registry `0.3.1` takes the front that tells a client when its pass has ended, and whose mirror
logs in again during a long copy; `0.3.2` takes the build whose mirror ends a copy from a source that is silent or too slow. The gateway and registry can now use an existing cert-manager
Issuer or ClusterIssuer. Services gateway `0.5.5` takes object names with a percent sign and limits the connections of one source address; `0.5.4` adds an opt-in tenant metering correlation header; `0.5.3` adds the gateway event ID and request start time to the tenant usage log; `0.5.2` takes HAProxy 3.2.31; `0.5.1` retries the reads of the AWS SDKs too, which `0.4.2` left out; `0.4.2` retries an unanswered
object read once; `0.4.1` takes a newer build of the HAProxy image, the same HAProxy 3.2.29; `0.4.0` can serve
pages from buckets without cookies, off by default; `0.3.3` finishes the uploads and
downloads it holds when a pod is replaced, for up to 295 seconds; `0.3.2` takes the chunked uploads of current AWS
clients. Platform `0.1.12` lets the portal patch KamajiControlPlanes, with which it lets Cluster API into clusters that have Allowed API CIDRs. Platform `0.1.11` lets the Database provider read the architecture of a Node, which the check of
MariaDB startup plugins needs. Platform `0.1.10` lets the portal list MachineSets and ProxmoxMachineTemplates to check which node images are in use.
Platform `0.1.9` lets the Database provider delete the object of a database's operator, which the removal of a
database that is not ready needs; `0.1.8` lets the Database provider make a Connection of mariadb-operator, with which it checks a new
password of a MariaDB database; `0.1.7` lets the Database provider enlarge a volume claim, which the growth of a full database disk
needs; `0.1.6` lets the Database provider delete a pod and a volume claim, which the rebuild of a database
instance needs; `0.1.5` names the machines that answer for the load balancer addresses
(`platform.metallb.nodeSelectors`; empty renders what `0.1.4` rendered).
Database `0.8.2` opens the ports between the pods of a Kafka or OpenSearch database only to those pods and the operators. No database instance restarts.
Database `0.8.1` keeps the backup objects of earlier runs by hand of a PostgreSQL, FerretDB or MySQL database, which the next run
removed from its list. No database instance restarts.
Database `0.8.0` adds opt-in [`postgresql.pgaudit`](../../docs/managed-dbaas.md#postgresql-runtime-offers) alongside query statistics on PostgreSQL 18 standard-trixie, and mounts the
[PostGIS and pg_cron packages](../../docs/managed-dbaas.md#switch-an-option-on-for-a-database) named in `postgresql.extensions`.
It also has the load balancer of a MySQL database select the proxies of its operator, and lets clients reach the read port 3307
of MySQL and MariaDB. The backup jobs of a MySQL database reach its instances. Existing databases take it with `bump-chart` once the provider pins it.
Database `0.7.6` adds the default-off [`mariadb.localesPlugin` operator pilot](../../docs/managed-dbaas.md#mariadb-locales-operator-pilot)
for the stock MariaDB 11.8.10 image on amd64. It does not enable the plugin on existing databases or move any published pins.
Database `0.8.0` replaces the pilot with [`mariadb.plugins`](../../docs/managed-dbaas.md#mariadb-startup-plugins), startup profiles
that the project API manages and that each instance checks. Off by default; `mariadb.localesPlugin` still works.
If you later re-pin an existing MariaDB cluster, the chart version change replaces its HAProxy pods as usual, even with the pilot off.
Database `0.7.5` adds `postgresql.queryStatistics`, off by default. Set it only at creation with PostgreSQL 18 and
`postgresql.osBase: trixie`; changing it on a running cluster can restart instances or remove SQL objects.
Database `0.7.4` updates the default `mariadb.haproxy.image` from `3.0.33-alpine` to `3.0.35-alpine`, pinned by digest.
Moving a MariaDB database from `0.7.3` replaces its TCP proxies without restarting the database instances. Clients must reconnect.
The platform BOM pins `0.8.2`. An existing database keeps its chart until `bump-chart`.
Database `0.7.3` has the proxies of a MariaDB ask for little and keep to two machines, and they and the frontend of a FerretDB leave a lost machine after half a minute; a MariaDB database on it needs Kubernetes 1.31 or newer. Database `0.7.2` has a MariaDB of several instances write its binary log to the disk before it answers a commit. Database `0.7.1` lets the backup jobs of a MariaDB run on a machine whose memory databases have taken; no release pins it. Database `0.7.0` makes MariaDB ready to be sold and changes no other engine; no release pins it.
Database `0.6.4` lets the backup schedule of a MariaDB change, limits the log that a PostgreSQL or
FerretDB database keeps for an instance that does not read it, and lets the volumes of a MySQL database grow. Database `0.6.3` turns TCP keepalive on. Database `0.6.2` keeps the machine of a database that an eviction would stop, and restarts a PostgreSQL or
FerretDB database of several instances through a switchover, and with three instances confirms its writes once a replica
has them. Database `0.6.1` closes open connections 5 seconds into a planned restart of a PostgreSQL or FerretDB
database, and starts the first backup after the restart that turning backups on makes. Database `0.6.0` runs a
new PostgreSQL database on the Debian 13 images and keeps an existing one on its image
([baseline](../../docs/managed-postgresql-version-baseline.md)). Sandbox `0.2.8` takes gVisor 20261225.0, busybox 1.38 and
pause 3.10.2; the BOM takes these in `0.3.0`. Sandbox `0.2.7`
takes a newer sandbox-proxy; `0.2.6` gives the warming deny-all policy a rule Cilium accepts.
Database `0.5.3` passes the path-style flag to the Barman base restore command. Before adopting `0.5.3` or later on a backup-enabled site, verify the plugin and its ObjectStore CRD support
`spec.configuration.data.restoreAdditionalCommandArgs` (present in plugin `v0.15.1`, absent in `v0.7.0`).
The split installer packages the checkout's chart and registers that version for a new provider. It skips
existing providers. The platform BOMs of `v0.19.0` and `v0.19.1` pin Kubernetes `0.3.3` (tenant clusters and a new
`pc-sandbox`) and `0.2.1` (the platform cluster), database `0.7.3`, platform `0.1.10`, registry `0.2.0` and sandbox `0.3.0`
by digest, and services gateway `0.5.1` in `v0.19.0` and `0.5.2` in `v0.19.1`; that of 0.17.1 pins Kubernetes `0.2.1` for all three, database `0.6.2`, platform `0.1.5`, services gateway `0.3.3`, no registry and sandbox `0.2.7`.
The BOM of `0.18.1` pins Kubernetes `0.3.2` for new tenant clusters and `pc-sandbox`, platform `0.1.9`, registry `0.1.0` and sandbox `0.2.7`.
Only the services gateway pin changed from `0.18.0` to `0.18.1`, from `0.4.0` to `0.4.2`, and it alone changes from `0.19.0` to `0.19.1`, from `0.5.1` to `0.5.2`.
Chart versions are independent of the app's version. A published version is never replaced: a
tag whose version is published with the same content is skipped, one whose version is
published with other content fails its job. These are release operations, not commands
to run during normal setup.
See [CI/release operations](../../docs/ci-release.md) for full verification.

ProxCloud pins the version per provider (`config.argocd.chartVersion` on the database and the
Kubernetes provider) and never resolves `latest`: an existing database or cluster keeps its pin
until something explicitly moves it.

## Working on it

```sh
helm lint deploy/charts/database-cluster -f deploy/charts/database-cluster/examples/values-postgresql.yaml
helm template test deploy/charts/database-cluster -n pc-demo \
  -f deploy/charts/database-cluster/examples/values-postgresql.yaml
```

`TestBuildValues` in `internal/cloud/dbaas/dbaas_test.go` pins every key the chart reads, and
is the guard against the two drifting apart.
