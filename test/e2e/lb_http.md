# Drill: host and path rules on a load balancer

`lb_http.py` sends real requests through one load balancer pair while it saves rules through two API replicas.
It needs Python 3 only. It edits **one** empty load balancer and empties it again. It creates and deletes nothing.
Use a disposable project on a lab you may break, never a customer's project.

Run the whole page once with Debian 13 appliances and once with Ubuntu 26.04 (`config.lbImage`).

## 1. Fixtures

- Nested Proxmox VE with two nodes or more, VRRP allowed between them, the QEMU guest agent in every VM, and the prepared appliance image on
  each node. A private subnet with outbound access and a public network on a plain bridge with at least two free addresses.
- Two API replicas on **one** PostgreSQL and the same `PROXCLOUD_ENCRYPTION_DEFAULT_KEY`, each reachable by its own
  address. A port-forward to each replica on the loopback is fine. Jobs, sync, quota and metering run.
- Every API, job and sync process on the new version. Read `X-Proxcloud-Api-Level` on both replicas.
- **HTTP routing and cookie sessions** offered on the Proxmox provider (**System > Cloud providers > the provider >
  New resources**). `GET /project/{id}/resource-types` then says `"lbHttpRouting": "edit"` for that provider on both replicas.
- Project A, disposable, with three servers on one private network, and project B, which must stay as it is.
  Project B is active and has a cloud location too. Without one every action there is a 400, before the check of who owns the load balancer.
- Three credentials:
  - **Manager of project A** and **manager of project B:** two people, each with the right to read the project and manage its cloud resources. The one of
    project B has no access to project A, also not as an owner or administrator of its organization. Use a personal access token with the scope `full`
    (from the account page, where the sign-in rules of the organization allow it), or the access token of a signed-in session if it stays valid for the whole run.
    A project token (`pct_…`) does not work for these two: no level of it can read `GET /project/{id}`.
  - **Reader of project A:** a project token of level `read`, or a person who may only read cloud resources. Not a personal access token with the scope `read`:
    that one answers 401 to every action, and the drill expects the 403 of a missing permission.
- Two certificates in project A from your own test authority: one for the shop host only, one for the assets host only.
- A new load balancer in project A, high availability on, without listeners. The host that runs the script reaches its public address on 80 and 443.

The three servers run this origin, with the marker as its first argument and its port as the second: `web-a 80`, `web-b 80` and `api 8080`.

```python
import http.server, os, sys

class Origin(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        ready = self.path == "/ready"
        scheme = ",".join(self.headers.get_all("X-Forwarded-Proto") or ["-"])
        body = b"" if ready else f"drill {sys.argv[1]} {self.path} {scheme}\n".encode()
        self.send_response(503 if ready and os.path.exists("/run/not-ready") else 200)
        self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

http.server.ThreadingHTTPServer(("", int(sys.argv[2])), Origin).serve_forever()
```

`touch /run/not-ready` makes `/ready` answer 503 while the port stays open. `rm /run/not-ready` takes it back.

## 2. Environment

Credentials come from files that only you can read (`chmod 600`), or from the variable without `_FILE`. There is no option for them on the command line.

```sh
export E2E_LB_API_A=https://<replica-a>/api/v1 E2E_LB_API_B=https://<replica-b>/api/v1
export E2E_LB_API_CA=<ca.pem of the API, when it is not a public one>
export E2E_LB_TOKEN_FILE=<file> E2E_LB_READER_TOKEN_FILE=<file> E2E_LB_FOREIGN_TOKEN_FILE=<file>
export E2E_LB_DISPOSABLE_PROJECT=<project A> E2E_LB_FOREIGN_PROJECT=<project B>
export E2E_LB_ID=<id of the load balancer's row> E2E_LB_VIP=<its public address>
export E2E_LB_SHOP_HOST=shop.example.org E2E_LB_ASSETS_HOST=assets.example.org
export E2E_LB_SHOP_CERT=<certificate id> E2E_LB_ASSETS_CERT=<certificate id>
export E2E_LB_CA=<ca.pem of the test authority>
export E2E_LB_WEB_A=<vm id>:80 E2E_LB_WEB_B=<vm id>:80 E2E_LB_API_SERVER=<vm id>:8080
```

The variables without `_FILE` are `E2E_LB_TOKEN`, `E2E_LB_READER_TOKEN` and `E2E_LB_FOREIGN_TOKEN`.
`E2E_LB_API_LEVEL` is the least API level both replicas must have (12). `E2E_LB_WAIT` is the longest wait for one effect, in seconds (1200, at least 1000): after a restart or a
resume the services sync, every 15 minutes, can be what loads a change.
The host names need no DNS: the script connects to `E2E_LB_VIP` and verifies the certificates against `E2E_LB_CA`. There is no way to switch that off.

## 3. Before the script

1. **A site from before the upgrade.** On the old version, give another load balancer a TCP, an HTTP and an HTTPS listener and send traffic. Note the SHA-256 of
   `/etc/haproxy/haproxy.cfg` on both appliances. Upgrade with the offer still off. After the next services sync the hash and the answers are the same.
2. **The console.** With the offer on, open the drill's load balancer. Add an HTTP listener with one rule, save, leave the page and open it again: the rule is there,
   and `GET /project/{id}/cloud/{lb}` reads the same. Remove the listener and its pools. The script refuses a load balancer that is not empty.
3. Note the meters of project A and the charges of project B (section 5).

## 4. The script

Each line is complete by itself: it starts from the empty load balancer and goes back to it.

| Command | What it shows | What you do when it prints `DO` |
| --- | --- | --- |
| `python3 lb_http.py access` | No credential, project B's token and the read-only token can neither read across projects nor change anything, on both replicas | nothing |
| `python3 lb_http.py routes` | A pool without rules, then the rules: both certificates and the default one, Host without regard to case, whole path segments, first match, 308, the empty default; a stale baseline on the second replica is a 409, a malformed rule a 400, both without an effect | nothing |
| `python3 lb_http.py sessions` | New clients reach both servers; a client with the cookie stays on one, also with the servers in another order and after the address moved to the other appliance | `systemctl stop keepalived` on the appliance that holds the address, later `start` |
| `python3 lb_http.py health` | A server that fails its check loses its clients to the other one; a pool that only a rule names and that is down answers 503 | the `/run/not-ready` file |
| `python3 lb_http.py offer` | With the offer closed: a middle rule can be removed alone, nothing can be added, moved or put back, and the last rule and the cookie can go | close the offer, later open it |
| `python3 lb_http.py delivery` | New content of a certificate reaches both appliances without an edit of the rules; a change that was saved and not yet loaded when API B went away is loaded everywhere after it is back | replace the content of the shop certificate (**Certificates**, the same names); stop the guest agent on both appliances; stop API B for a minute and start it; start the guest agents |
| `python3 lb_http.py suspension` | A suspended project reads its load balancer and its health and takes no edit; a change that waited at the suspension is not loaded while it lasts, also not by a services sync, and is loaded after it | stop the guest agents; suspend the project; resume the two appliances in Proxmox and start the guest agents; run a services sync and paste its answer; enable the project |

**Guest agents:** `systemctl stop qemu-guest-agent` on an appliance keeps the platform from loading anything on it, while it goes on serving. Log in by
SSH or the Proxmox console, not through the agent.

**API B:** stop the process itself, not only its address. The drill wants reads and saves through it to fail for some seconds, and a change that waits meanwhile.

**Suspension:** the platform pauses the VMs of a suspended project, and a paused appliance could not show that a change stays away. So resume the **two appliances** in Proxmox, nothing else.
At every full and half hour the platform can pause them again: resume them in the first ten minutes after one. If they are paused again later, resume them when the drill waits for an answer at the end.
Start the services sync by hand, as an operator with `admin:service:manage`, when the drill asks for it: `POST /api/v1/admin/job/external-service/sync?serviceId=<id>`, with the id it prints.
The answer comes at the end of the sync: `{"data":{"serviceId":"<id>","ready":true}}`. Paste it into the drill's terminal as one line. A sync counts only when it is `ready`
and both appliances and the address answered all the time. Otherwise the drill asks for another one, and fails as `inconclusive` when none counts in time.
The drill compares what the platform **recorded** as loaded on each appliance. Compare the files too: `sha256sum /etc/haproxy/haproxy.cfg` on both appliances is the same
before you suspend the project and before you enable it again.

Several names in one call run one after another. The exit status is 0 when every control passed, otherwise 1 with a line
`FAIL <phase>: <control>: <reason>`. The output holds no credential, no cookie and no text of an answer.

During the switch of the address and a reload, connections can fail for some seconds. The script waits for the new state, it does not claim an uninterrupted service.

- **`competing edit`:** somebody else changed the load balancer. The script stops and leaves the configuration as it is. Look at it, then empty it by hand.
  Every configuration of the script has a pool `drill-…` with a name of its own for each run. The script never removes rules without that pool.
- **A cleanup that fails** says so. Read the row, then empty it by hand.
- **`uncertain`:** a save got no answer and can still arrive, now or later. The cleanup waited for it in vain. Make sure that no API process still works on it
  (restart both replicas), read the load balancer again, and empty it by hand if it holds rules.
- **After a failure in `offer`, `delivery` or `suspension`:** open the offer, start the guest agents and API B, or enable the project, before the next run.

## 5. Meters

For the hours of the drill compare project A with a pair without rules: `instance` and `volume` for two appliances, `instance_traffic` of each appliance once,
and `floating_ip` for **one** address. Rules, cookies, health checks and certificates have no charge of their own, and there is no `load_balancer` meter.
Project B has the same resources and charges as before. `TestPVETrafficOfALoadBalancerPairCountsOnce` and `TestPVETrafficOverlappingPasses`
(`test/integration/lb_traffic_test.go`) pin the count of the traffic.

## 6. The Gateway of a Kubernetes cluster

A separate check, on a cluster of its own with its own public address. It does not depend on the offer above, and the script has no part in it.
Create the Gateway and the HTTPRoute of
[Several hosts and paths on one public port](../../docs/managed-k8s-gateway-api.md#several-hosts-and-paths-on-one-public-port) with healthy `api` and `web` Services.
Here the origins may be any two servers whose answers you can tell apart.

1. `kubectl -n application get gateway,httproute -o yaml`: the Gateway is `Programmed`, the route `Accepted` with `ResolvedRefs`.
2. `kubectl -n application get service -o yaml`: the Service that NGINX Gateway Fabric made has both annotations. Note its address. `kubectl -n application describe service` shows no warning event.
3. Send the probes, with `VIP` set to that address and `CA` to your test authority:

   ```sh
   probe() { curl --silent --show-error --max-time 10 --cacert "$CA" --resolve "$1:443:$VIP" --write-out ' %{http_code}\n' "https://$1$2"; }
   for host in shop.example.org assets.example.org; do probe $host /api/x; probe $host /apix; probe $host /; done
   curl --silent --show-error --max-time 10 --cacert "$CA" --resolve "shop.example.org:443:$VIP" --header 'Host: unlisted.example.org' \
     --write-out ' %{http_code}\n' https://shop.example.org/
   for host in shop.example.org assets.example.org; do
     openssl s_client -connect "$VIP:443" -servername $host -CAfile "$CA" -verify_return_error </dev/null 2>/dev/null | openssl x509 -noout -ext subjectAltName -fingerprint -sha256
   done
   ```

   `/api/x` reaches `api` on both names, `/apix` and `/` reach `web`. The unlisted Host reaches neither. Each name has its own certificate.
4. Remove the whole rule with the `/api` match from the HTTPRoute, nothing else. `/api/x` now reaches `web`. Put the rule back: it reaches `api` again.
   Gateway, Service, address and certificates did not change.
5. Delete the HTTPRoute and the Gateway. The Service goes through its finalizer, and once the load balancer has settled, its address is no longer a resource of the project.
   Do not set the annotation that keeps an address. Then delete the cluster the normal way.

## 7. Rollback and removal

These steps delete resources. Do them by hand, on fixtures made for them.

1. **Rollback.** Close the offer. Remove every rule and cookie on the **new** version, in every project, and wait until both appliances are current.
   Stop the API and job processes, then start the old version. A load balancer without rules serves as before. An old version drops rules it finds when it
   next writes the row, so never go back with rules in place.
2. **Deleting a load balancer with rules.** Give a disposable load balancer the rules and delete it. Repeat with the provider's API unreachable:
   the delete fails or waits, and succeeds when it is tried again afterwards. Both VMs, their disks and the address are gone. The certificates stay and are no longer in use.
3. **Deleting a project with rules.** The same for a project that holds such a load balancer, also with the provider away for the first try.
4. **The organization last**, once it has no project left.
5. At the end: no appliance, address reservation or public address is left, no certificate says it is in use by a deleted load balancer, no charge goes on, and project B is as it was.

## Record

Note for each distribution the version, the API level of both replicas, each command with its exit status, and every step of sections 3, 5, 6 and 7 that was not done.
