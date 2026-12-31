# Pull through a project registry mirror

The operator must enable the worker and the upstream in **Container registry settings**. Mirrors are off by default. Docker Hub requires a separate choice even when other public hosts are allowed. Check Docker's terms before allowing the service. The worker needs DNS, the registry, the portal and outbound HTTPS on port 443. A platform apply generates its own key. Never put the key or a project login in Helm values.

1. Open **Container registry → Mirrors**. Choose a host such as `ghcr.io`, not a URL. The registry must be public over HTTPS. Private addresses and foreign layer URLs are refused.
2. Use a pull-only login and a test image such as `owner/app:v1`. The worker checks the tag before replacing a login. For GitHub use a classic token with `read:packages`; for Quay use a read-only robot. With Docker Hub use a read-only access token. A registry with a separate login domain is supported only for Docker Hub's `auth.docker.io`.
3. Without a login, tick **No login**. Only public images work. Anonymous pulls share the site's address limit, which can give a 429. `registry.k8s.io` requires this option.
4. Log in to the project registry as usual. Pull by tag first, for example `docker pull registry.example.org/PROJECT/mirror/ghcr.io/owner/app:v1`. For Docker Hub official images include `library/`, as in `mirror/docker.io/library/nginx:1.27`. Use the actual project prefix displayed by the console. Only linux/amd64 is cached. Pulls by digest never start a download, and the referrers API lists local content only.

Anyone with project pull access can read cached images, even after the upstream login is revoked. If the source is unavailable or rate-limited, a cached tag can still be used. If the source reports a missing tag, the registry refuses that tag and requests checked removal. A slow first pull can return 429 after a minute; the copy continues for up to one hour. The project pays for its own storage. The front applies the same project quota as for ordinary pushes.

If the upstream refuses an image, check the repository name and the login's pull rights. The worker remembers the refusal for that exact tag for one minute. Other images still refresh. Only a refusal of the login itself stops new copies and freshness checks across the mirror. Save a working login to resume them. In either case, cached images remain available.

Before publishing a tag, the worker asks the portal for a fresh pass for the same mirror version. If you removed the mirror or changed its login during the download, the worker stops instead of publishing with the old pass. Retry the pull after a login change. The new login does not inherit the old login's cached tag checks or retry window. Already uploaded blobs still count toward storage until the registry reclaims them.

**Images** shows cached tags and pull history. Use **Life cycle** to preview or change the mirror's rules. The default removes tags unused for seven days. Remove all its rules and save to switch this off. Protect tags needed for restarts: a running node may use an image without asking the registry. A mirror-wide failure pauses automatic cleanup; a refusal of one image does not. Removing the mirror stops new jobs and schedules removal of cached tags after outstanding passes expire. A deployment or import can hold up removal. Untagged images still count until registry garbage collection releases their storage.

A full quota does not pause cleanup: the rules go on removing old cached tags, which makes room for new ones.

If the operator switches mirrors off, or takes a host off the allowlist, automatic cleanup of those mirrors pauses, because a removed tag could not be fetched again. Their cached images stay and are billed. The **Mirrors** tab remains as long as the project has a mirror: use **Remove mirror** there, or delete single tags under **Images**. After the operator switches mirrors off, the next platform apply removes the worker.

Each preview page checks the listed tags against the local registry without contacting the upstream or counting a pull. If a tag disappeared or now points to a different digest, wait for the next activity update and preview again. A preview does not reserve a tag: the scheduled run checks it again before removal.
