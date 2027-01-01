# Reverse DNS lab drill

Run only on a fresh, disposable nested Proxmox lab. The drill deletes the servers, projects, organization, reverse zones and DNS provider it creates. It switches two dedicated fixture networks on, then restores their previous settings. It does not test delivery to real mail providers or change public DNS.

## DNS fixtures only

On a Linux Docker host with Compose, Python 3 and `dig`, run from this directory:

```sh
python3 drill.py --dns-only
python3 drill.py --dns-only --bad-ptr  # must exit 1 with “authoritative PTR mismatch”
```

Compose starts site PowerDNS, the provider's parent PowerDNS and an Unbound recursive resolver. A second fixture authority plays the old /24 provider, a third-party alias target and a stale secondary. No ports are published. The network is private to the drill; its `192.0.2.0/24` range must not overlap any other Docker network on this host. The PowerDNS API key in Compose is a public fixture constant, not a credential for any real server.

## Full run

- Start the API from the release candidate with scheduled and maintenance jobs enabled. Allow both API replicas to reach the fixture network (TCP 53 and site TCP 8081). Configure their host name lookup to resolve `ns-site.example.org`, `ns-parent.example.org` and `ns-other.example.org` via the fixture resolver at `192.0.2.55:53`. Do not redirect general lab DNS to this resolver; it only serves the fixture hierarchy. Keep the fixture network unreachable from tenant guests.
- Give the Proxmox provider two empty, isolated public bridges. Set their CIDRs to `198.51.100.0/24` and `203.0.113.128/27`, with allocation ranges such as `198.51.100.10-198.51.100.19` and `203.0.113.140-203.0.113.149`. The lowest free address must be reusable; leave the node fixtures (`198.51.100.251`–`.253`, `203.0.113.158`) outside the pools. Configure a small cloud-init image and flavor, and allow projects to use both bridges. Enable project-token creation. Do not set up reverse DNS before running.
- Use an existing lab customer account and usable billing profile. The script makes a separate organization owned by this account and two projects within it. Use an operator token that can manage providers, reverse DNS, organizations and projects. The customer token must be an account token, not a project token; the script makes short-lived project tokens itself.
- Export the following settings in the environment; do not put credentials in command arguments, shell history or output.

| Variable | Value |
| --- | --- |
| `XPT_DISPOSABLE` | `1`, only on the isolated lab. |
| `XPT_API` | First API base URL ending in `/api/v1`. |
| `XPT_ADMIN_TOKEN`, `XPT_CUSTOMER_TOKEN` | Operator and customer bearer credentials. |
| `XPT_OWNER`, `XPT_BILLING_PROFILE` | Customer account subject and existing lab billing profile ID. |
| `XPT_PVE`, `XPT_NETWORK`, `XPT_CLASSLESS_NETWORK` | Proxmox service ID and the two public bridge IDs. |
| `XPT_IMAGE`, `XPT_FLAVOR` | Cloud-init image and small server flavor IDs. |
| `XPT_API_2` | Direct URL to a different replica on the same database. Optional; required for point 08. |
| `XPT_PSQL` | A `psql` invocation for the lab DB (use a service definition or password file, not a connection string with a password). Optional; required for hold-lift, concurrency, project-reference and rollback checks. Reads inspection rows and takes one session advisory lock; does not edit DB data. |
| `XPT_ROLLOUT`, `XPT_PREVIOUS_IMAGE`, `XPT_CURRENT_IMAGE` | Optional lab-only rollout command and exact image references. The command receives the image as its last argument and must wait until it serves the same API and DB on both replicas. The previous release must be below API level 11. Required for point 10. |
| `XPT_SITE_STOP`, `XPT_SITE_START`, `XPT_RESOLVER_STOP`, `XPT_RESOLVER_START` | Optional paired command overrides for stopping and starting these drill fixtures (for example, a lab SSH wrapper). Must be idempotent and act only on the named fixture. Defaults to Compose. |
| `XPT_PDNS_IMAGE`, `XPT_RESOLVER_IMAGE` | Optional image overrides for the fixture servers. |

Run `python3 drill.py --console`. At the prompts, use the real admin and customer consoles connected to this lab. In the admin console, choose the provider and /24 network the drill just created or selected, open the four-step zone setup, and check delegation when prompted. In the customer console, set `mail.example.org` on the drill project's server. The script checks the resulting API state; launching with `--console` alone does not pass the console steps. Without that option, it drives the same setup via API and reports the console point skipped.

Budget 20–35 minutes: server builds and rollouts are site-dependent, and the hold checks wait for the actual 300-second PTR TTL and a maintenance pass. Point 10 runs during point 07, while the address is held. Point 08 queues a PUT and DELETE on distinct replicas behind the actual address lock; both must wait, and the later DELETE must win. With that lock removed, the queue assertion fails. The drill prints `PASS`, `FAIL` or `SKIP` for each point it reaches. A skip is not a pass; either failure or skip gives exit code 1. Cleanup runs on failure or interruption and reports refusals rather than force-deleting anything. If cleanup cannot reach the API, recover via the operator guide's delegation and cleanup steps, or discard the disposable lab. Do not reuse it as a release pass.
