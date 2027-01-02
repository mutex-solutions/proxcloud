# Writing a one-click app

Start with [web-server](../apps/web-server/app.yaml). It installs nginx on one Debian 13 server. The customer supplies a host name. The app asks for a public address, two ports, one DNS record and a certificate, then gives the customer a link. The scripts run **as root in the customer's guest**. An app ships with the release, not as an upload, and is off until an operator enables it.

## Files and checks

Create `apps/<name>/app.yaml` and a directory for each role. Each role needs two scripts, `apply` and `health`, starting with `#!/bin/sh` or `#!/bin/bash`. The portal starts both with `/bin/sh`, whatever the first line says. A script that needs bash starts itself again before its first command: `[ -n "${BASH_VERSION:-}" ] || exec /bin/bash "$0" "$@"`. Put supporting text files in the role directory. The only other file at the app root is an optional `icon.svg`, for display as a base64 image, never inline HTML.

Use UTF-8 text, regular files and short relative paths that fit in a USTAR archive. No links, absolute paths, `..` components, backslashes or control characters in paths. The limits include the manifest and icon: 64 files, 64 KiB each, 256 KiB total. The bundle contains files in name order, without local timestamps or ownership. Its SHA-256 digest identifies the exact archive.

From the repository root, run:

```sh
go test ./internal/apps
```

This checks every embedded app against the files on disk, validates its manifest, checks the scripts with `sh -n` or `bash -n` and reopens the archive. It also runs the web server's `apply` script in a temporary directory with stand-ins for the package manager, nginx and systemd. It does not start a guest.

To run the `apps` CI shard locally, use Docker on a Linux host that can run privileged systemd containers:

```sh
docker build --target apps -t proxcloud-app-test:debian-trixie \
  -f test/integration/images/debian-trixie.Dockerfile test/integration/images
APP_TEST_IMAGE_DEBIAN=proxcloud-app-test:debian-trixie \
  go test -tags=integration,guest -count=1 -run '^TestApp' ./test/integration
```

The image saves Debian's signed package indexes and downloads the packages without installing them. The test installs from that cache with the mirror unavailable. Except for [Mail server](testing.md#mail-guests), which has its own `mail-guest` job, it pushes each embedded app into a fresh guest, repeats installation, changes settings, checks certificate replacement where applicable and checks health before, during and after a service stop. It also exercises each service from outside its guest and checks for leaked credentials. When adding an app, add its package names to the image target and an external check to `test/integration/app_guest_test.go`. The guest of `vpn-tailscale` has no network, so its test never contacts Tailscale. It checks the package's signature, a restart and which packets the router forwards.

The Headscale case uses a Debian guest with two dummy interfaces to check private routes across a `systemd-networkd` restart. On a separate isolated bridge it runs Caddy, Headscale and the kernel router with their shipped capabilities and checks the advertised UDP endpoint. It needs the Docker Compose plugin, `/dev/net/tun`, `setfacl`, `jq`, `curl`, Python 3 and the pinned images (pulled if absent). It uses a test CA and stand-ins for sign-in, policy and maintenance. It does not publish ports or contact an identity provider.

`TestAppHeadscaleSignIn` runs the real `vpn-auth` and `vpn-policy` against the pinned Dex, Headscale and Headplane on an isolated bridge, with a second Dex as the customer's provider. `TestAppHeadscaleFence` loads the rules around Dex in a guest and tries them from network namespaces. Neither contacts Google, Microsoft or GitHub: for those the test only checks that the pinned Dex accepts the settings. Both need the image above, with `python3-bcrypt`.

## Manifest

Use one YAML document. Unknown keys are errors. The [complete example](../apps/web-server/app.yaml) shows the spelling and case of the keys.

- `schema`: `1`. `name`: the directory name, matching `[a-z][a-z0-9-]{1,30}`. Never reuse a retired name for a different app.
- `version`: three numbers such as `1.0.0`. Raise it for an update. `title` and `summary` describe the service in plain text. `stability` is a label, `preview` or `stable`.
- `licences`: list each installed product's `name`, `licence` and `url`. `downloads`: list the host names the scripts contact. Operators need to know what software and network access the app requires.
- `needs`: normally empty. A request grants no rights. Every capability must be granted to this app by name in [capability.go](../internal/apps/capability.go). See [Capabilities and platform hooks](#capabilities-and-platform-hooks).

### Form and secrets

`form` is an ordered list. For example:

```yaml
form:
  - {key: mode, type: choice, label: Delivery, options: [local, relay], default: local}
  - {key: password, type: secret, label: Relay password, for: [server], required: true, showIf: {key: mode, equals: relay}}
generated:
  - {key: adminPassword, type: password, for: [server]}
```

- `key` starts with a lower-case letter, followed by up to 30 letters, digits or hyphens. Form and generated keys must remain distinct after conversion to environment names. `label` names the field; `help` explains it.
- `type`: `text`, `secret`, `number`, `boolean`, `choice` (list the allowed strings in `options`), `email`, `emails` (comma-separated), `domain`, `hostname`, `url` (HTTP or HTTPS without credentials), `cidr` (IPv4 network), `networks` (only for the [VPN apps](#vpn-apps)), or `note` (display text, not input). Names must be below a public suffix. No wildcards or IP addresses in name fields.
- `default` supplies a missing value, never a secret. `required` rejects an empty value. `pattern` is a Go regular expression; use `^` and `$` to match the whole value. `fixed` prevents later changes. Single quotes, backslashes and control characters are refused so a field cannot break out of a shell assignment.
- `showIf` compares an earlier public field `key` with `equals`, a single value or a list of alternatives. Hidden fields are neither required nor stored. They contribute no environment variable, secret file or DNS record.
- `advanced: true` groups a field under **Advanced** without changing its validation or visibility. A required advanced field must have a nonempty default.
- `for` lists recipient roles. With more than one role, specify it on every secret and generated value. Only a `secret` with exactly one named role can use `once: true`. Its file goes away after that role's `apply`, even on failure. An omitted ordinary secret keeps its saved value.
- Each `generated` entry has a `key`, `type` and optional `for`. Types are `password`, `token`, `key32` (32 random bytes in base64) and `rsa2048` (PEM private key). Existing values stay unchanged unless explicitly regenerated. Set `fixed: true` on a value that only the first install reads, such as an initial administrator password: the portal then refuses to regenerate it. Never put credentials in the manifest, script, output, arguments or URLs.

### Servers, records and results

`roles` lists one to four servers in installation order. Give each a unique `name` in the same format as the app name, an `image` slug, a minimum `size` (`vcpu`, `memoryMiB`, `diskGiB`, all positive), and `timeoutMinutes` for `apply` (1–60). `public: true` requests a public address. `certificate: true` requires that address and at least one A record pointing at this role.

Each `allow` entry opens one `port` (1–65535) for `protocol` `tcp` or `udp`. `from` is `any`, another role's name, or `project` for the provider's project address pool. `project` is not valid on a public role. Neither `any` nor `project` can be a role name. Request only necessary ports. Do not rely on access to private mirrors or outbound TCP port 25.

Use placeholders only in defaults, notes, DNS and finish text. Substitution is literal, once, not a shell or template language. `${form.key}` refers to a public input (an earlier one in the form), `${role.server.privateIp}` and `${role.server.publicIp}` to addresses, and `${generated.signing.public}` to the base64 public half of an RSA key. Never reference a secret or private key. Quote placeholders in flow-style YAML.

- Each `dns` entry has `name`, `type` and `value`. Use a `domain` or `hostname` field alone or with fixed labels before it, for example `www.${form.domain}`. A single A record at exactly `${form.hostname}` with a `hostname` field also allows a cloud-provided name. Its key need not be `hostname`.
- A DNS record can use `showIf` just like a field, for example `showIf: {key: mode, equals: relay}`. All records must pass validation, including hidden ones. An A record for a role's certificate cannot have `showIf`.
- Only DNS names and values can use `${app.id}`. For example, `pxc${app.id}._domainkey.${form.domain}` gives each installation its own DKIM selector. Supply the ID even when previewing such records.
- A records take only `${role.server.publicIp}` for a public role. CNAME, SRV and TXT are allowed. Wildcards, `_acme-challenge`, NS and CAA are forbidden: an app must not take over a zone or its certificate proofs. MX and policy TXT beginning with `v=spf1`, `v=DMARC1`, `v=DKIM1`, `v=STSv1` or `v=TLSRPTv1` require the `mail` capability, granted only to the app named `mail`. The checks run again after substitution. Only one SPF record may be visible at each name.
- `finish.links` contains `label` and `url` (HTTP or HTTPS). `finish.logins` contains `label`, `user` and `password`: the **key** of a generated password or token, not its value. `finish.notes` is a list of plain strings.

## Capabilities and platform hooks

Some apps need work that only the platform can do, such as choosing firewall rules from the project's networks. That work is Go code, a hook in [cloud_app_hooks.go](../internal/platform/project/cloud_app_hooks.go). The platform finds the hook by the capability in `needs`. A manifest cannot name one. An app without a capability has no hook.

| Capability | Granted to | Hook |
|---|---|---|
| `mail` | `mail` | `mail` |
| `vpn-networks` | `vpn-tailscale`, `vpn-headscale` | `vpn-networks/<app name>`, one for each app |

A hook is a set of functions. The platform calls them in this order. A function that is not set does nothing.

| Function | When | What it does |
|---|---|---|
| `Check` | In the advisory check and in a create, before anything is reserved. For a VPN also before a server that was never built is ordered again. | Adds problems, details for the form and the node the server needs. It changes nothing. |
| `Rules` | For each role, when its firewall is set up and when access is opened. | Adds firewall rules to those of the manifest. |
| `BeforeNames` | At the end of the address step, before DNS tasks are shown, and again right before DNS records are written. | Keeps a record of the addresses the names will point to. An error ends the run before a record changes. |
| `BeforeApply` | Right before the environment of `apply` is sent. | Returns the prepared values. Only a VPN can have them. |
| `AfterRun` | Once health is good and the DNS records are written. | Changes the app's row and instance in memory. The run stores them with its last checkpoint, not before. If it fails, its changes are dropped. The step runs again, or the run fails if the server is not the one the app made. |
| `View` | When the detail of the app is read. | Adds tasks and details. If it fails, the detail shows a fixed message and no links. |
| `Forget` | When an app with this hook is deleted, before its instance goes. When a project is deleted, every hook is called once for the whole project. | Removes what the hook keeps. If it fails, the instance stays and the delete can be sent again. |

Every function can be called again after an interruption, so it must tolerate repetition. The delivery of a renewed certificate calls none of them. An HTTP error of `Check` reaches the customer with its sentence, so use fixed text without form values, provider answers or guest output. Any other error becomes a general message.

### VPN apps

The names `vpn-tailscale` and `vpn-headscale` are reserved for the VPN apps. Each must request `vpn-networks` and have this field:

```yaml
- {key: networks, type: networks, label: Networks, required: true}
```

Its value is a list of 1 to 16 different network IDs of the project, never address ranges. The key is always `networks`. The field cannot have a default, a pattern, `showIf`, `for` or `advanced`, and no placeholder can refer to it. A `prepared` field is optional and must be a `boolean`.

The scripts do not see the IDs. `BeforeApply` turns them into checked values in the environment:

- `FORM_NETWORKS`: at most 64 IPv4 ranges with a space between them, for example `10.1.0.0/24 10.2.0.0/16`. It is empty when no network is left. The script then has to stop forwarding.
- `FORM_PREPARED`: `true` or `false`, only if the form has `prepared`. It can differ from what the customer chose.

Both are absent when `APP_REASON` is `certificate`. A script must not change routes or forwarding in such a run.

For other runs, `apply` must remove forwarding to old destinations, including established flows, before enabling new ones. Source-NAT forwarded packets to the VM's private address. `health` must check that the active forwarding list matches `FORM_NETWORKS`. The portal removes obsolete VM firewall grants before `apply` and opens new ones only after `health` succeeds.

The router of `vpn-tailscale` has two more scripts besides `apply` and `health`. The platform starts them with `sh`, as their files are not executable:

- `vpn-status` prints one JSON object with fixed fields, or `{"state":"unknown"}` if it does not understand the daemon. It says that a sign-in link is open, never which one.
- `sign-in OPERATION MODE [NODE]` prints the sign-in link and nothing else. `OPERATION` is a UUID that stays the same when a request is sent again. `MODE` is `open`, `renew`, `without-rule` or `other-account`; only the last needs `NODE`, the router's current node ID. Exit codes: 2 wrong arguments, 3 not possible in this state, 4 no link came, 5 another run is at work.

`apply` joins an account only if the router never joined one and no link is open. Any other run changes the networks and nothing else. What the `tailscale` command prints goes nowhere, because it can hold a link. The daemon writes its links to its own log, so that log is off: nothing in the journal, no buffer on the disk and no upload (`TS_NO_LOGS_NO_SUPPORT`). Tailscale gives no support for such a machine, and its client stops the connection in an account that has network flow logs turned on. `TestVPNTailscale*` in `internal/apps` runs all four scripts with a stand-in for the client.

The [Tailscale status and sign-in API](api.md#vpn-apps-preview) uses these fixed commands. Serve the sign-in endpoint over TLS. If an ingress terminates TLS, keep the API listener on the internal network and have the ingress replace `X-Forwarded-Proto` with the protocol it served. Never capture sign-in response bodies in access logs or traces.

The server of `vpn-headscale` has two helpers for sign-in and access rules. They print nothing but the answer of `status`, and end with exit code 1 on any doubt:

- `vpn-auth config` writes the settings of Dex, Headscale and Headplane and the firewall rules around Dex. `revoke` expires the devices of people who may no longer join and reads the list again. `owner` signs in to the dashboard inside the server with the local administrator, reads the list of devices there and checks that this account is the Owner. `health` checks the Owner and the firewall rules.
- `vpn-policy seed` writes the access rules for the selected networks, unless somebody changed them. `approve` approves these routes for the router and waits until they are in effect. `status` prints a JSON list such as `[{"cidr":"10.1.0.0/24","state":"ready"}]`. The states are `ready`, `no_rule` and `unknown`. It reads the networks from the router's own record, because the environment has none after the delivery of a certificate.

`apply` stops the router first and starts it after `revoke`, `seed` and `owner`. A failure in one of them leaves forwarding stopped.

A VPN is part of a release only when its hook has all of `Check`, `Rules`, `BeforeApply`, `AfterRun` and `View`. Otherwise operators and customers do not see it and nobody can order it.

The server of a VPN leads into the customer's networks, so it allows less than the server of another app. Power actions and reads stay. The console and its output, SSH keys, security groups, backups, snapshots, images and changes to its disks and addresses are refused. The log of its scripts is sealed as for every app. Only `POST /apps/{rid}/reveal` returns it, to callers with `api_access`.

## Guest contract and review

Source `/etc/proxcloud-app/env` with `. /etc/proxcloud-app/env`. It contains single-quoted assignments for `APP_ID`, `APP_NAME`, `APP_VERSION`, `APP_ROLE`, `APP_REASON`, `FORM_<KEY>` for visible public inputs and `ROLE_<NAME>_PRIVATE_IP`, `_PRIVATE_GATEWAY`, `_PUBLIC_IP` for every role. `APP_ID` is 12 lower-case hexadecimal digits and never changes, so use it in the names of accounts, databases and directories. Unknown addresses are empty. Environment names are upper-case with hyphens replaced by underscores. Quote expansions and validate for the destination format; never `eval` a value.

The guest receives role files under `/opt/proxcloud-app/current/<role>/`, ordinary and generated secrets in `/etc/proxcloud-app/secrets/<key>`, one-time inputs in `/run/proxcloud-app/once/<key>` and TLS files `fullchain.pem` and `privkey.pem` under `/etc/proxcloud-app/tls/`. These paths are for root. Keep secret files private. Script output is saved for diagnosis; do not print secrets even on errors or enable shell tracing.

Reviewers should check each script line by line:

1. `apply` must tolerate interruption and repetition for `install`, `update`, `settings` and `repair`. The reason stays `install` until a run has succeeded, also when the settings or the version change before. In the same way it stays `update` after an update that failed, also for a retry or other settings. Use signed packages, wait for package locks and stop on errors. `-o DPkg::Lock::Timeout=600` waits for the dpkg lock during `apt-get install`, but not for the list lock during `apt-get update`. Retry `update` with a delay and a limit, as in [web-server](../apps/web-server/server/apply). A power loss or the time limit of a run can stop `dpkg` in the middle. `apt-get` then refuses every installation until `dpkg --force-confold --configure -a` has run and, when an update was cut between packages that depend on each other's exact version, `apt-get --no-remove -y -f install` too. When an installation fails, run both and install again, as the same script does. Preserve customer files, users and passwords. Never replace or remove data unless the app owns it. Restore the previous configuration if validation fails.
2. For `APP_REASON=certificate`, only test the configuration and reload the service. Do not reinstall packages or reset settings.
3. `health` must change nothing, finish within 20 seconds and return zero only if the service answers. Test the real name and certificate locally before DNS or public access is available. Do not turn off TLS verification.
4. Compare the declared software, downloads, ports, secret recipients and DNS changes with the scripts. Check a second run, changed settings, certificate replacement and a stopped service. Verify that neither success nor failure exposes a secret.
