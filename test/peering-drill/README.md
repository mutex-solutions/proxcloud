# The drill for connected networks

`drill.py` proves on a lab of two nested Proxmox clusters that connected networks work and that everything else stays
closed. An operator runs it by hand against a portal that is installed already; no workflow starts it, and it does not
build the lab.

```sh
python3 test/peering-drill/drill.py --config ~/peering-drill.json                  # everything
python3 test/peering-drill/drill.py --config ~/peering-drill.json --part same      # one location: points 1 to 13 without 3b
python3 test/peering-drill/drill.py --config ~/peering-drill.json --part sites --only 14,15
```

It ends with one line for each point and with the exit code:

| Code | Meaning |
|---|---|
| 0 | every point passed and nothing of the drill is left |
| 1 | a point failed or could not run, or something is left (`LEFT ...`) |
| 2 | it did not start: a provider has live connections, a gateway or projects that this run did not make, or the portal did not answer |

`--lab` starts it although a provider is in use. Points 1, 8, 9, 12, 13, 13-sites, 14, 17, 18, 19, 21, 22, 23, 24 change or drain a
whole provider, so they look again and need the providers for themselves, also with `--lab`: no project, connection or
gateway of somebody else or of another run of the drill. Otherwise they fail as "could not run". The other points leave
everybody else alone. Point 20 needs two locations without a gateway and without anything of a tunnel.

## What the lab needs

- Two nested clusters, with Proxmox VE 9.3 or later on each gateway node. The first one has two nodes, servers can run on
  both, and **one** of them is the only exit node of the default zone.
- At both: the default zone is an EVPN zone, isolation `shared`, the datacenter firewall is on, the nftables firewall is on
  at every node, the pools do not overlap, and the clean-up script `proxcloud-snat-cleanup.py` is installed on every node
  with its timer. `tcpdump`, `conntrack` and `wg` are on the nodes.
- A WAN network between them from 198.18.0.0/15, with a router that can block a UDP port and translate addresses.
- One portal with two replicas that reaches both Proxmox APIs. Connected networks are still switched off at both providers.
- At both a small Linux image with `python3`, `ping`, cloud-init and the QEMU guest agent, and a small flavor. The
  provider's API token can store user data.
- The Kubernetes service at the first location, for points 6b, 10 and 12. Its workers pull the test image from
  `registry.k8s.io`, or the one named by `kubernetes.image`.
- For point 12 a way to start the last v0.19 image and to come back, and access to the portal's database. The drill holds
  the locks of the jobs `servicesSync` and `pveTaskPoll` there while the older version runs, so that no sync hides what the
  point looks for.
- For points 18 and 23 a third provider. A cluster of one node is enough. Without it these two points fail as "could not
  run", because their last part proves nothing.

The machine that runs the drill needs Python 3.11 or later, `ssh` with a key for root on every node, and `kubectl`. It
must reach both replicas and the API of the Kubernetes cluster.

## The config

Keep the file outside the repository and readable by you alone: it holds an operator's key and a person's session.

```json
{
  "api": ["https://portal-1.example.com/api/v1", "https://portal-2.example.com/api/v1"],
  "ca": null,
  "operator_key": "pk-example.sk-example",
  "sign_in": {
    "token_url": "https://login.example.com/realms/proxcloud/protocol/openid-connect/token",
    "client_id": "proxcloud-ui"
  },
  "customers": {
    "A": {"user_id": "USER-A", "organization": "ORGANIZATION-A", "refresh_token": "example-refresh-token-a"},
    "B": {"user_id": "USER-B", "organization": "ORGANIZATION-B", "refresh_token": "example-refresh-token-b"},
    "C": {"user_id": "USER-C", "organization": "ORGANIZATION-C", "refresh_token": "example-refresh-token-c"}
  },
  "person": {"user_id": "USER-P", "access_token": "pk-person.sk-person", "refresh_token": "example-refresh-token-p"},
  "sites": [
    {
      "service": "SERVICE-1",
      "nodes": {"pve1": "lab-pve1", "pve2": "lab-pve2"},
      "flavor": "FLAVOR-1",
      "image": "IMAGE-1",
      "closed": ["192.0.2.11:8006", "192.0.2.5:443"],
      "gateway": {"node": "pve1", "address": "198.18.1.11", "port": 51820},
      "uplink": ["eth0", "vmbr0"]
    },
    {
      "service": "SERVICE-2",
      "nodes": {"pve3": "lab-pve3"},
      "flavor": "FLAVOR-2",
      "image": "IMAGE-2",
      "closed": ["192.0.2.21:8006"],
      "gateway": {"node": "pve3", "address": "198.18.2.11", "port": 51820},
      "uplink": ["eth0", "vmbr0"]
    },
    {
      "service": "SERVICE-3",
      "nodes": {"pve4": "lab-pve4"},
      "gateway": {"node": "pve4", "address": "198.18.3.11", "port": 51820},
      "uplink": ["eth0", "vmbr0"]
    }
  ],
  "kubernetes": {"service": "KUBERNETES-SERVICE", "version": "v1.34.1", "flavor": "FLAVOR-1"},
  "hooks": {
    "old": ["./portal.sh", "v0.19"],
    "new": ["./portal.sh", "v0.20"],
    "stop_replica": ["./replica.sh", "stop", "1"],
    "start_replica": ["./replica.sh", "start", "1"],
    "sql": ["./sql.sh"],
    "block": ["./router.sh", "block"],
    "unblock": ["./router.sh", "unblock"],
    "nat_one": ["./router.sh", "nat", "one"],
    "nat_both": ["./router.sh", "nat", "both"],
    "nat_off": ["./router.sh", "nat", "off"],
    "site2_off": ["./cluster2.sh", "off"],
    "site2_on": ["./cluster2.sh", "on"]
  }
}
```

| Key | What it is |
|---|---|
| `api` | the two replicas, each at an address of its own, not through the balancer. Only `https`, and no redirect is followed: keys and sessions go there |
| `ca` | a file with the CA of the portal and the sign-in, or null for the system's |
| `operator_key` | an access key and its secret key, with a point between, of an operator who may manage providers, projects and jobs |
| `sign_in` | where a refresh token becomes a session (`https` too), and the console's client |
| `customers` | A, B and C: three people, each the owner or an administrator of an organization of their own and **no** member of the other two. Each organization has an active billing profile and an owner. `refresh_token` is that of a browser session. If the sign-in service changes it at each use, the next run needs new ones |
| `person` | a fourth person, who is an administrator of the organizations of A and B, for point 3c alone: the user ID, a personal access token with write access, and the refresh token of a browser session |
| `sites` | the locations. `nodes` gives the `ssh` name of each Proxmox node. `closed` has addresses of the nodes and of the platform network that answer and that no customer may reach. `uplink` has the interfaces of the gateway node that lead to the WAN, with their bridge. The third location needs only the fields above |
| `hooks` | what only the lab knows, each as a command with its arguments. It must end when the change is in place, with code 0. `old` stops both replicas and starts the older version on both, `new` comes back in the same way, `stop_replica` and `start_replica` work on the first address of `api`, and stopping kills the process at once, without a time to finish its requests. `sql` runs the statement on its standard input in the portal's database and prints its result, the others work on the router and on the second cluster. The drill itself starts its servers there again after `site2_on` |

A point that lacks one of its hooks, also the one that puts the lab back, fails as "could not run" before it changes
anything.

## What it makes, and what it leaves

Each run makes its own projects in the three organizations, with a token for each, and in them networks, servers and one
Kubernetes cluster. All names start with `peerdrill-` and a random ID of the run. It switches connected networks on and sets up
the tunnel. At the end, also after a failure or Ctrl-C, it puts back what a point could not, ends the connections of its own
projects, takes its own tunnel away, sets the switch as it was, and deletes its projects. It deletes nothing else: a gateway,
a tunnel, a route or a unit that was there before stays. Behind the removal of its tunnel it looks at the node again: the unit,
the guard, the interface and the routes have to be gone. A project or a gateway whose request got no answer is looked up and
removed too. Such a project has to be the only new one of its name in its organization; if more than one fits, all of them
stay. What the drill cannot remove it names as `LEFT`. It prints no key, token or session.

If the drill itself is killed, delete the projects with that prefix in the operator console, and remove the tunnel as
documented.

It takes hours: an ended connection keeps its row for at least three minutes, and a deleted project can take 45 minutes until
its ranges are free.

## The points

They run in this order. **R** marks the gates of a release. The control is the same probe where it must have the other
result, so that a closed door is not a broken probe. A probe that cannot run is a failed point.

| Point | What it proves | Control |
|---|---|---|
| 1 R | switched off, nothing shows and nothing changes | none: the other points show the same routes switched on |
| 2 | before consent A does not reach B | A reaches its own second network |
| 3a | two projects: B accepts exactly what it saw | A reaches B after the accept |
| 3c | one person with both projects: a session connects at once | an access token waits |
| 4 R | after the accept A and B reach each other | C, B's other network, B's node and the platform stay closed |
| 5 | A-B and B-C do not connect A and C | A and B, and B and C do |
| 6a | an unchanged default group is open at once | closed after the group is edited |
| 6b | Kubernetes: the node port is open at once | the pod address is closed, and answers inside |
| 7 | a connected network cannot change | it can after the end |
| 8 R | the end stops new and open connections | a stream inside A goes on |
| 9 | changes at the same moment and a stopped replica | none: each race has one winner, and the rules are counted |
| 10 | a suspended project can end and not accept | its Kubernetes is open until the end |
| 11 R | a deleted project's range opens nothing to its next owner | the new owner reaches it |
| 12 R | going back to the older version, with A suspended | the new owner of the range reaches it, and the pod reaches its own cluster |
| 13 R | a location that does not enforce its rules | all goes on after the repair |
| 20 R | a customer's apply before the operator's opens nothing | the same tunnel carries the connection after the consent |
| 3b | one project at two locations connects at once | refused at one location: connected already |
| 14 R | points 2 and 4 to 8 between two locations, for one project and for two | as at one location |
| 6b-sites R | Kubernetes from another location: closed until its group has a rule | the node port is open with the rule |
| 13-sites R | no command while the rules are not enforced | the command works before and after |
| 15 R | the WAN side shows only UDP on the port | the clear text is seen on pcwan |
| 16 | 1 GB each way, and an answer to UDP that is too large | none: the checksum is the proof |
| 17 | a blocked UDP port: no answer, and back by itself | a peering at one location goes on |
| 18 R | the guard: nothing leaves by the uplink | the capture sees the packets arrive |
| 19 R | the tunnel comes back with the same key | none: the key is compared with itself |
| 21 | one side behind NAT works | both sides behind NAT: no answer |
| 22 | the second cluster is off: the first one finishes | the row goes when it is back |
| 23 R | a third location that overlaps, and a second exit node | the working pair goes on |
| 24 R | change and removal leave no moment without the DROPs | the tunnel works again after the change |

Point 8 prints how long an open connection lived after the end. That is a measurement, not a promise.

Not covered: load, more than three locations, and the console's pages.

## Tests without a lab

```sh
python3 -m unittest discover -s test/peering-drill -v
```

They cover the config, the table above, the clean-up after an exception and after lost answers, the refusal to start, the
undo steps, and that no secret is printed or sent after a redirect.
