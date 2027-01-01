# Writing a one-click app

Start with [web-server](../apps/web-server/app.yaml). It installs nginx on one Debian 13 server. The customer supplies a host name. The app asks for a public address, two ports, one DNS record and a certificate, then gives the customer a link. The scripts run **as root in the customer's guest**. An app ships with the release, not as an upload, and is off until an operator enables it.

## Files and checks

Create `apps/<name>/app.yaml` and a directory for each role. Each role needs two scripts, `apply` and `health`, starting with `#!/bin/sh` or `#!/bin/bash`. Put supporting text files in the role directory. The only other file at the app root is an optional `icon.svg`, for display as a base64 image, never inline HTML.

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

The image saves Debian's signed package indexes and downloads the packages without installing them. The test installs from that cache with the mirror unavailable. It pushes each embedded app into a fresh guest, repeats installation, changes settings, checks certificate replacement where applicable and checks health before, during and after a service stop. It also exercises each service from outside its guest and checks for leaked credentials. When adding an app, add its package names to the image target and an external check to `test/integration/app_guest_test.go`.

## Manifest

Use one YAML document. Unknown keys are errors. The [complete example](../apps/web-server/app.yaml) shows the spelling and case of the keys.

- `schema`: `1`. `name`: the directory name, matching `[a-z][a-z0-9-]{1,30}`. Never reuse a retired name for a different app.
- `version`: three numbers such as `1.0.0`. Raise it for an update. `title` and `summary` describe the service in plain text. `stability` is a label, `preview` or `stable`.
- `licences`: list each installed product's `name`, `licence` and `url`. `downloads`: list the host names the scripts contact. Operators need to know what software and network access the app requires.
- `needs`: normally empty. A request grants no rights. Every capability must be granted to this app by name in [capability.go](../internal/apps/capability.go).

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
- `type`: `text`, `secret`, `number`, `boolean`, `choice` (list the allowed strings in `options`), `email`, `emails` (comma-separated), `domain`, `hostname`, `url` (HTTP or HTTPS without credentials), `cidr` (IPv4 network), or `note` (display text, not input). Names must be below a public suffix. No wildcards or IP addresses in name fields.
- `default` supplies a missing value, never a secret. `required` rejects an empty value. `pattern` is a Go regular expression; use `^` and `$` to match the whole value. `fixed` prevents later changes. Single quotes, backslashes and control characters are refused so a field cannot break out of a shell assignment.
- `showIf` compares an earlier public field `key` with `equals`, a single value or a list of alternatives. Hidden fields are neither required nor stored. They contribute no environment variable, secret file or DNS record.
- `for` lists recipient roles. With more than one role, specify it on every secret and generated value. Only a `secret` with exactly one named role can use `once: true`. Its file goes away after that role's `apply`, even on failure. An omitted ordinary secret keeps its saved value.
- Each `generated` entry has a `key`, `type` and optional `for`. Types are `password`, `token`, `key32` (32 random bytes in base64) and `rsa2048` (PEM private key). Existing values stay unchanged unless explicitly regenerated. Set `fixed: true` on a value that only the first install reads, such as an initial administrator password: the portal then refuses to regenerate it. Never put credentials in the manifest, script, output, arguments or URLs.

### Servers, records and results

`roles` lists one to four servers in installation order. Give each a unique `name` in the same format as the app name, an `image` slug, a minimum `size` (`vcpu`, `memoryMiB`, `diskGiB`, all positive), and `timeoutMinutes` for `apply` (1–60). `public: true` requests a public address. `certificate: true` requires that address and at least one A record pointing at this role.

Each `allow` entry opens one `port` (1–65535) for `protocol` `tcp` or `udp`. `from` is `any`, another role's name, or `project` for the provider's project address pool. `project` is not valid on a public role. Neither `any` nor `project` can be a role name. Request only necessary ports. Do not rely on access to private mirrors or outbound TCP port 25.

Use placeholders only in defaults, notes, DNS and finish text. Substitution is literal, once, not a shell or template language. `${form.key}` refers to a public input (an earlier one in the form), `${role.server.privateIp}` and `${role.server.publicIp}` to addresses, and `${generated.signing.public}` to the base64 public half of an RSA key. Never reference a secret or private key. Quote placeholders in flow-style YAML.

- Each `dns` entry has `name`, `type` and `value`. Use a `domain` or `hostname` field alone or with fixed labels before it, for example `www.${form.domain}`. A single A record at exactly `${form.hostname}` with a `hostname` field also allows a cloud-provided name. Its key need not be `hostname`.
- A records take only `${role.server.publicIp}` for a public role. CNAME, SRV and TXT are allowed. Wildcards, `_acme-challenge`, NS and CAA are forbidden: an app must not take over a zone or its certificate proofs. MX and policy TXT beginning with `v=spf1`, `v=DMARC1`, `v=DKIM1`, `v=STSv1` or `v=TLSRPTv1` require the `mail` capability. The checks run again after substitution.
- `finish.links` contains `label` and `url` (HTTP or HTTPS). `finish.logins` contains `label`, `user` and `password`: the **key** of a generated password or token, not its value. `finish.notes` is a list of plain strings.

## Guest contract and review

Source `/etc/proxcloud-app/env` with `. /etc/proxcloud-app/env`. It contains single-quoted assignments for `APP_ID`, `APP_NAME`, `APP_VERSION`, `APP_ROLE`, `APP_REASON`, `FORM_<KEY>` for visible public inputs and `ROLE_<NAME>_PRIVATE_IP`, `_PRIVATE_GATEWAY`, `_PUBLIC_IP` for every role. `APP_ID` is 12 lower-case hexadecimal digits and never changes, so use it in the names of accounts, databases and directories. Unknown addresses are empty. Environment names are upper-case with hyphens replaced by underscores. Quote expansions and validate for the destination format; never `eval` a value.

The guest receives role files under `/opt/proxcloud-app/current/<role>/`, ordinary and generated secrets in `/etc/proxcloud-app/secrets/<key>`, one-time inputs in `/run/proxcloud-app/once/<key>` and TLS files `fullchain.pem` and `privkey.pem` under `/etc/proxcloud-app/tls/`. These paths are for root. Keep secret files private. Script output is saved for diagnosis; do not print secrets even on errors or enable shell tracing.

Reviewers should check each script line by line:

1. `apply` must tolerate interruption and repetition for `install`, `update`, `settings` and `repair`. Use signed packages, wait for package locks and stop on errors. `-o DPkg::Lock::Timeout=600` waits for the dpkg lock during `apt-get install`, but not for the list lock during `apt-get update`. Retry `update` with a delay and a limit, as in [web-server](../apps/web-server/server/apply). Preserve customer files, users and passwords. Never replace or remove data unless the app owns it. Restore the previous configuration if validation fails.
2. For `APP_REASON=certificate`, only test the configuration and reload the service. Do not reinstall packages or reset settings.
3. `health` must change nothing, finish within 20 seconds and return zero only if the service answers. Test the real name and certificate locally before DNS or public access is available. Do not turn off TLS verification.
4. Compare the declared software, downloads, ports, secret recipients and DNS changes with the scripts. Check a second run, changed settings, certificate replacement and a stopped service. Verify that neither success nor failure exposes a secret.
