# Metal Stage A: operator ledger

This ledger prepares assignments for a dedicated-machine pilot. An operator can reserve a private VNet address in portal IPAM after a read-only Proxmox check, and then [attach the machine](#attach-and-detach-the-machine) to that network. Neither the binding nor a handover receipt qualifies a site, attaches a server, opens forwarding, changes power, or authorizes going live.

The whole way of one machine: [wire command on the node](#set-up-the-wire-on-a-node), [qualify the node](#qualify-a-node), [enrol the machine and make the lease](#record-an-assignment), [hold an address](#optional-hold-one-private-ipv4-address), verify the offline handover, [attach](#attach-and-detach-the-machine), check, detach or begin the return, retire.

## Enable the ledger

Deploy this API version on **all replicas** before enabling Metal. Set `PROXCLOUD_METAL_A_ENABLED=true` (or `proxcloud.metal.a-enabled: true`) to mount the routes on the existing Admin API. With the flag off they are absent. Only the existing Admin API operator credentials and signed-in operators of the [console](#operator-console) can call them. Turning them off leaves inventory, evidence and live deletion holds intact. Do not roll back to a release without the deletion fence while a Metal lease is open; restore an API version with the fence if you need to reconcile a hold.

## Operator console

The console of a signed-in operator has the page **System > Physical servers** while the ledger is on. It uses the same routes under `/api/v1/admin/metal` instead of `/admin-api/v1/metal`, with the operator permission `admin:service:manage`. Reservations by hand, offline handover, attaching a port, proofs of delivery and retirement, network addresses, GPU and BIOS profiles, worker checks and adoption after a loss of the engine database have no form there: send those to either address. With a `hosts` section in the site file the page also has the tab **New nodes** ([guide](metal-hosts.md)).

## Site file: wire and engine

`PROXCLOUD_METAL_SITE_FILE` names a JSON file that describes the one Metal location of this installation. Without it the ledger works as described below, with no node qualification and no direct engine connection. The API reads the file once at its start: after a change, restart every replica. A missing, unknown or wrong field stops the start and the error names it. The file holds paths of secrets, never the secrets.

```json
{
  "site": "default",
  "serviceId": "<ID of the Proxmox provider>",
  "wire": {"bridge": "vmbr9", "mtu": 1450, "portTemplate": "debian-13", "portStorage": "local-lvm"},
  "engine": {
    "url": "https://ironic-portal.example:6386",
    "caFile": "/etc/proxcloud/metal/ca.crt",
    "username": "portal",
    "passwordFile": "/etc/proxcloud/metal/password"
  }
}
```

| Field | Meaning |
| --- | --- |
| `site`, `serviceId` | The region of the machines, as in their enrolled `site`, and the provider their nodes belong to |
| `wire` | The bridge that carries the machine wires on every eligible node, the path MTU (1280 to 9216), and the image slug and storage for port VMs. Required, except on a site that has `hosts` and no `rental`: there it may be left out as a whole |
| `engine` | Optional. The portal API of the [Ironic site package](ironic-packaging.md): an `https://` origin, the CA that signs its certificate, and the basic-auth login of its `portal/htpasswd`. It turns on the [record comparison](#optional-compare-an-offline-lease-to-an-ironic-node-record) and replaces the gateway socket |
| `rental` | Optional, needs `engine`. Settings for installs by the engine; opens the [rental stock routes](metal-delivery.md#rental-stock-setup) and supplies the class slugs. All of it but `isoBaseURL` is required once it is there |
| `hosts` | Optional, needs `engine`. How new servers are installed as Proxmox nodes. All of it is required once it is there |

`rental` has these fields:

- `service`: `bridge` (not the wire bridge, and not a project's network), `cidr`, `gateway`, `agentFirst` and `agentLast` (addresses for the install agent; each machine that is prepared, installed, returned or quarantined holds one), `allow` (list of `ip:port`: agent API and install media), `conductorCidr` (from where the engine calls agents)
- `dns`: list of resolver addresses
- `images`: `slug`, `name`, `source` (below `file:///artifacts/os-images/`), `sha256`, `format` (`qcow2` or `raw`), and optional `gpu`. `gpu: true` approves the image for machines with GPU cards, see [GPU machines](metal-delivery.md#gpu-machines)
- `classes`: `slug`, `name`, `vcpus`, `ramMb`, `diskGb`. For [machines with GPUs](metal-gpu-profiles.md#rent-out-machines-with-gpus) also `gpuModel` and `gpuCount` (1 to 64), and optionally `gpuProfile` with `gpuProfileVersion`
- `isoBaseURL`, optional: the `http://` or `https://` origin, without a path, where the engine reaches this API. It turns on [installations from a customer's own ISO](metal-iso.md#allow-it-for-operators). The image slug `iso` is reserved for them

`hosts` has these fields:

| Field | Meaning |
| --- | --- |
| `iso`, `isoSHA256` | Absolute path of the prepared Proxmox installer, the same file for every API replica, and its SHA-256. `make server-media` makes it. The API reads the whole file once before it uses it, and again when another file is there |
| `baseURL` | The `http://` or `https://` origin, without a path, where the install engine reaches this API to get the image. The [engine's network policy](ironic-packaging.md#rendering-and-site-network-boundary) must let it out to there |
| `cidr`, `gateway` | The management network of the cluster, IPv4, and its gateway. A new server gets a static address in it |
| `dns`, `domain` | Address of the resolver and the domain of the nodes, in lower case: node `pve-4` is installed as `pve-4.<domain>` |
| `filesystem` | `ext4`, `xfs` or `zfs`, on one disk |
| `sshKeys` | 1 to 20 public keys, one line each, without options. They are the only way to log in as `root`: the root password is random and nobody gets it |
| `mailto` | Where the node sends its mail |
| `country`, `keyboard`, `timezone` | As the installer of Proxmox names them, such as `de`, `en-us`, `Europe/Berlin` |
| `testTarget` | `ip:port`, IPv4, outside `cidr`, that a customer's server may reach. The test of a new node connects to it |

```json
"hosts": {
  "iso": "/var/lib/proxcloud-server-media/proxmox.iso",
  "isoSHA256": "<64 hexadecimal digits>",
  "baseURL": "http://192.0.2.10:3000",
  "cidr": "198.51.100.0/24", "gateway": "198.51.100.1",
  "dns": "192.0.2.53", "domain": "pve.example",
  "filesystem": "zfs",
  "sshKeys": ["ssh-ed25519 AAAA… ops@example"],
  "mailto": "ops@example.com",
  "country": "de", "keyboard": "en-us", "timezone": "Europe/Berlin",
  "testTarget": "192.0.2.80:443"
}
```

The image is one file for all servers. It holds a placeholder for the answer file, and the API puts the answer of one server in its place while it serves the image to the engine. A server's address in the image has a token that belongs to one installation of that server.

**[New physical servers as Proxmox nodes](metal-hosts.md)** is the guide: what you need, how to switch it on, one server from the box to open, and what to do when it stops.

With Metal enabled, the `hosts` section makes the [new Proxmox server routes](api.md#new-proxmox-servers)
available on both operator APIs. You can use them without enabling rentals or configuring a wire. Put the
prepared image on every API replica and install the engine before starting the API. When maintenance
jobs are off, operators can list and inspect existing hosts but cannot change them. After restoring a
database, compare the live cluster membership with the recorded closed nodes before resuming placement
or clearing the Metal fence: a node that joined after the backup may be missing from the restored gate.
Start the API with the maintenance jobs off until that is done: [the steps](metal-hosts.md#after-a-restored-database).

Before enrolling a new node, leave the server powered off. Give ProxCloud its node name, static address, chassis serial, management MAC, and Redfish login. Use an unused address in `hosts.cidr`, not the gateway, network or broadcast address, and a separate address for Redfish. The API checks every registered Proxmox provider, including disabled providers. Its token must be able to read the member list and have `Sys.Audit` on `/` or each `/nodes/{node}` to list disks. All members must be online, and at least one member of the destination provider must have its address in `hosts.cidr`.

The check boots the inspection system only if the server is off. Right before that, it gives the server a new record at the engine, because only then does the engine read the power from the BMC on request. Leave the server off until the check ends. If somebody starts it in the seconds between the two, the engine refuses the inspection, sends no power-off and no reset, and the check stops. An inspection that gets no answer leaves the server on as well. This needs the inspect interface `proxcloud-off-only` of the [engine package](ironic-packaging.md): chart `0.1.2` or later, or the Compose files of that time. An engine without it refuses the new server. The check matches the serial and MAC, rejects disk serials already reported by a cluster member or enrolled to another machine (upper and lower case count as the same), and lists what it found. It does not erase or install anything and cannot tell whether a disk is empty. If the check stops, read the reason and check the server's power at its BMC before trying again. To correct an identity or login entered incorrectly, cancel and enroll again.

When the server is `checked`, compare the reported disks with the hardware. **Installation erases everything on the selected disk.** Back up anything you need first. Choose the system disk by serial and type the chassis serial exactly to approve this check. A disk serial containing a wildcard cannot be used. ProxCloud checks the server again before inserting the image. If the chassis, management MAC, disk serials or disk sizes no longer match, it stops without starting the installer.

Leave power and virtual media under the install engine's control. The installer boots once and powers off on success. ProxCloud waits for two readings at least a minute apart, ejects the image, starts the server from disk and removes the engine record, the saved BMC login and the root password hash. `installed` does not mean the node has joined the cluster yet.

If the installer powers off in under three minutes or runs for over 90 minutes, check the console and power state at the BMC. Do the same if the portal lost contact after requesting the installer boot and never saw the server running. A `stopped` installation may already have written the disk. ProxCloud does not start the installer again without a fresh check and approval.

After the installation, the node name is closed for placement before the server joins the cluster, and it stays closed until the node is opened. In between, ProxCloud runs one VM on the node in a throwaway EVPN network. The VM must open a connection to `testTarget` (a refused one is not enough) and must not reach port 8006 of the new node or of another member. The node needs an Ubuntu or Debian template for this, and the provider must isolate its networks with EVPN. ProxCloud removes the VM and the network after the test. If something is left, the test has not passed and the result names it. If an SDN zone with the ID of the test's zone is there already, the test stops, changes nothing and names it. Before opening, ProxCloud reads the node again: its address in the cluster, that it is online, the quorum, the nftables host firewall, the storage of the default storage profile, and that it has no VMs besides the templates. The portal sees only the VMs in its own pools, so `make servers` looks for all others as root right before it asks the portal to open. If a check fails, the node stays closed and the answer names every reason.

A stopped server never installs itself again: a retry goes on with the join, or with a new check if the installation did not finish. You can cancel a server only while it is not a member of any registered cluster, and not while it is joining: wait until `make servers` has reported the end of the join or its failure. Take a node that has joined out with `make remove-node` first. Cancelling does not touch the server's power.

Before going back to a version that does not support `hosts`, open or cancel any new node in progress, then remove the `hosts` section from the site file. Without a `wire` section the rest of the file is not valid: [put back the earlier file or unset the variable](metal-hosts.md#before-you-go-back-to-an-older-version).

With the Helm chart, mount one existing Secret that holds the three files and set the variable through the values the chart already has:

```yaml
api:
  extraEnv:
    - {name: PROXCLOUD_METAL_A_ENABLED, value: "true"}
    - {name: PROXCLOUD_METAL_SITE_FILE, value: /etc/proxcloud/metal/site.json}
  extraVolumes:
    - name: metal-site
      secret: {secretName: proxcloud-metal-site} # keys site.json, ca.crt, password
  extraVolumeMounts:
    - {name: metal-site, mountPath: /etc/proxcloud/metal, readOnly: true}
```

On a site that the installer made, the same values go under [`proxcloud.portal_values`](install.md#more-portal-settings).

With Docker Compose, make a directory for `site.json`, `ca.crt` and `password` that only the API's user (UID 10001) can read:

```sh
install -d -o 10001 -g 10001 -m 0700 /etc/proxcloud-metal
install -o 10001 -g 10001 -m 0400 site.json ca.crt password /etc/proxcloud-metal/
```

In the file they are below `/etc/proxcloud/metal/`, as above. Append `:compose.metal.yaml` to `COMPOSE_FILE` in `deploy/compose/.env`, add `METAL_SITE_DIR=/etc/proxcloud-metal` and run `./proxcloud-up.sh install`. The other switches of these guides are the keys `METAL_ORDER_ENABLED`, `METAL_DELIVERY_ENABLED`, `METAL_PROFILES_ENABLED`, `METAL_WORKER_CHECK_ENABLED` and `METAL_WORKER_INTENT_ENABLED` in `.env`. After a change of a file alone, run `docker compose restart api`. The API container must reach the address in `engine.url`.

The network policy of the Ironic package admits only `networks.portalProxy`: set it to the addresses the API pods have there. Do not set the two gateway variables together with the file; the API refuses to start.

## Set up the wire on a node

Every node that carries machines needs the wire bridge of the site file and one rule: frames on that bridge are not connection-tracked. Without the rule a machine reaches closed ports of VMs of any project on the same node, because Proxmox accepts a known connection before every other firewall rule and a machine can forge the first frame of one. The machine's traffic is still tracked and filtered where it enters the network of its project.

**Switch.** Do this first:

- The port of a machine is an access port: one fixed VLAN, untagged. The switch refuses tagged frames on it. All other data ports of the machine are off.
- That VLAN is the machine's `wire_vlan`: one machine, no router, no other exit, and a number outside all ranges of the site, of customers and of management.
- The port to the Proxmox node carries only wire VLANs, all tagged, and no untagged (native) VLAN. A change of assignment needs no change on the switch.

**Node.** Get the command for one node and its network card, bond or VLAN interface that leads to the switch. It needs the site file; bridge and MTU come from there. The answer is plain text:

```sh
curl -fsS -H "Authorization: Bearer $TOKEN" "$PORTAL/admin-api/v1/metal/wire-script?node=pve1&port=eno2"
```

Read it, then paste it into a root shell on that node. It is safe to run again and then interrupts nothing. It stops and changes nothing when it runs on another node, when the port has an address, belongs to a bridge, bond or VLAN interface, or is used in another network file, when its MTU is too small, or when a bridge of that name exists that the command did not make. Remove a wire bridge that you made by hand first.

| File on the node | Purpose |
| --- | --- |
| `/etc/proxcloud-wire.nft` | The rule, in an nftables table of its own |
| `/usr/local/sbin/proxcloud-wire-guard` | Checks the rule and loads it when it is missing. When that fails, it sets the bridge down and drops every frame of the port |
| `/etc/network/interfaces.d/zz-proxcloud-wire` | The VLAN-aware bridge without an address. It runs the guard before and after the bridge comes up: at boot and at every network reload |
| `proxcloud-wire.service` and `.timer` | Run the guard every 15 seconds |

The timer alone is no protection: a rule that is lost can be missing for up to 15 seconds. So check at these moments too:

- **Before you open a port**, run `proxcloud-wire-guard` on the node. It must print `OK` and exit with 0. A script that was generated, or run once, is no reason to open.
- **At the start of a port VM**, let the guard refuse the start without the rule. Only `root` on the node can set this. The storage, here `local`, must allow snippets:

  ```sh
  mkdir -p /var/lib/vz/snippets && ln -sf /usr/local/sbin/proxcloud-wire-guard /var/lib/vz/snippets/proxcloud-wire-guard
  qm set <VMID> --hookscript local:snippets/proxcloud-wire-guard
  ```

**When the wire is closed.** `proxcloud-wire.service` is failed, `journalctl -t proxcloud-wire` names the time, and the machines on the node have no network. Correct the cause (`nft -f /etc/proxcloud-wire.nft` shows it), then run the wire command again: the guard itself never brings the bridge up. The next network reload also brings it up once the rule loads.

**When the rule was lost.** The journal says that it was lost and is loaded again, for example after `nft flush ruleset`. A machine can have left tracked connections behind in that time, and they stay valid while it uses them. Close the ports of the machines on this node, delete the records of each machine address with `conntrack -D -d <address>` and `conntrack -D -s <address>`, or restart the node, then test and qualify the node again.

**Undo**, as root on the node, only after the last machine of the node is isolated: its port is closed and its port VM is deleted. The command stops and changes nothing while a VM is connected to the bridge or names it in its configuration. It takes the bridge away first and the rule last:

<!-- metal wire: undo -->
```sh
bash -c "$(cat <<'NODE_WIRE'
set -eu
shopt -s nullglob
F=/etc/network/interfaces.d/zz-proxcloud-wire
stop() { echo "STOP: $*. Nothing was changed."; exit 1; }
[ -e "$F" ] || stop "no wire of the command on this node"
set -- $(awk '$1 == "iface" || $1 == "bridge-ports" {print $2}' "$F")
[ $# = 2 ] || stop "$F is not as the command wrote it"
for p in /sys/class/net/"$1"/lower_*; do [ "${p##*/lower_}" = "$2" ] || stop "${p##*/lower_} is still connected to $1"; done
a=$(grep -lE "bridge=$1(,|$)" /dev/null /etc/pve/local/qemu-server/*.conf /etc/pve/local/lxc/*.conf || true)
[ -z "$a" ] || stop "these machines still name $1: $(echo $a)"
ifdown "$1" || true
if [ -e "/sys/class/net/$1" ]; then echo "NOT COMPLETE: $1 is still there and keeps its rule. Run this again"; exit 1; fi
rm "$F"
systemctl disable --now proxcloud-wire.timer
rm -f /etc/systemd/system/proxcloud-wire.service /etc/systemd/system/proxcloud-wire.timer /usr/local/sbin/proxcloud-wire-guard
systemctl daemon-reload
tc filter del dev "$2" ingress pref 1 protocol all matchall 2>/dev/null || true
nft delete table bridge proxcloud-wire || true
rm -f /etc/proxcloud-wire.nft
echo "The wire of $2 is gone from this node."
NODE_WIRE
)"
```

## Qualify a node

With a site file, a machine gets a network address only on a node that you qualified. A lease on any other node, site or provider is refused with `409` and the reason.

1. [Set up the wire](#set-up-the-wire-on-a-node) on the node and test it with a disposable machine: routing, answers from outside, and that closed ports of other servers and projects stay closed. Keep the report in your own system.
2. `POST /admin-api/v1/metal/qualifications` with `node` and `evidence_ref` (the identifier of that report). The portal reads the rest itself and saves it with your identity: a revision of the saved provider (all its addresses, the login and the trust settings), the root certificate of the cluster that answers, the `wire` settings, the wire bridge as Proxmox lists it, the start time of the node by its own clock, and the installed versions of `pve-manager`, `pve-firewall`, `proxmox-firewall`, `libpve-network-perl` and `ifupdown2`. The node must be online. The portal reads all of it twice: when the node restarts or a value changes in between, it answers `409` and saves nothing. Other lines of the bridge, such as `post-up` commands, can hold a password: only a keyed hash of them (`bridge_options_mac`) is saved and shown, so a change is still noticed.
3. `GET /admin-api/v1/metal/qualifications` lists what is saved, with the reason in `ended` when a qualification is over.

Each address request compares the saved values with the live ones. When one differs, for example after a Proxmox upgrade, or when the node was restarted (or its clock was set by more than ten seconds), the request is refused with the reason and the qualification is over for good: putting the old version back does not revive it. Test again and send a new `POST`; it replaces the saved one. Addresses that are already held stay held. Delivered rentals and machines that are bound to a Kubernetes cluster are the one exception: after a restart alone their [ports open again](metal-delivery.md#when-a-proxmox-node-restarts) without a new test.

Proxmox lists only the bridges of `/etc/network/interfaces`. For a bridge in a file of `/etc/network/interfaces.d`, `bridge_config` is `null` and the portal does not see its settings. It never sees nftables rules, cabling or the switch configuration. A qualification says nothing about those at a later time: test and qualify again after you change one.

## Record an assignment

Routes below are relative to `/admin-api/v1/metal`. Use the normal Admin API `data` response envelope and `limit` / `marker` list paging. All reference fields are opaque identifiers (e.g. `OPS-123`), not report content, commands, URLs or credentials.

1. `POST /machines` with `qualification_ref` and `identity`: `site`, `serial`, `system_id`, `data_mac`, `disk_serials`, `switch`, `switch_port`, `wire_vlan`, `proxmox_node`. Record only operator-verified inventory. Each chassis serial, MAC, site switch-port, site wire VLAN and disk serial can appear once. A machine that was written off frees all of them; after the retirement of a lease its disk serials stay taken. A machine without an assignment can be [corrected or written off](metal-delivery.md#a-machine-that-was-repaired-or-cannot-be-repaired). Keep identifiers canonical across enrollment records. `GET /machines` lists enrollment records; `GET /leases` lists assignments.
2. `POST /leases` with `project_id`, `machine_id`, stable `request_id`, and `approval_ref`. This records an operator's approval reference for an existing enabled project. It permits one open assignment per project and one lifetime assignment per machine. A retry with the same project, request ID and payload returns the original lease, not a second assignment; a changed payload is a conflict.
3. Read `GET /leases/{id}` for the current `generation`, `revision`, and state. Submit a `POST /leases/{id}/transitions` with `project_id`, that `generation` and `revision`, `action`, unique `evidence_ref`, and any required `observation`. `GET /leases/{id}/receipts` lists accepted transitions with the operator identity, timestamp and recorded evidence; here the marker is a revision. An exact retry returns the original receipt, even if the lease has moved on. A stale request with different evidence or action does not change the lease.

| Action | Prerequisite | Result |
| --- | --- | --- |
| `verify_offline_handover` | `reserved`, project still enabled; observation matches the complete enrolled `identity`, with `powered_off`, `forwarding_closed` and `previous_path_gone` all explicitly true | `offline_handover_verified`; no network or delivery action. Only now can the machine be attached |
| `quarantine` | `reserved`, `offline_handover_verified` or `returning`; evidence reference for the uncertainty | `quarantined`; hold remains in force and the port is closed |
| `begin_return` | `reserved`, `offline_handover_verified` or `quarantined`; evidence reference for authorized cleanup/reconciliation | `returning`; hold remains in force and the port is closed. The API shuts down and erases nothing |
| `retire` | `returning`; complete matched identity and offline observation, plus `sanitization_refs` with one nonempty report reference for every enrolled disk serial and no extra disks | `retired`; the port VM is deleted, then the address is released and the live project hold ends; this machine is never returned to stock. Refused while the port is not confirmed closed |

An observation is a trusted operator assertion about externally collected proof, not a provider measurement. On missing or conflicting proof, quarantine and keep the lease. There is no timeout, forced release, tenant action, rental, automatic cleanup, or return to stock. Keep pending evidence in the operator's approved system and record only its references. The ledger performs no billing.

## Optional: hold one private IPv4 address

While the lease is `reserved`, `POST /leases/{id}/network` with `project_id`, `generation`, `revision`, `service_id`, `vnet`, `cidr` and `ip`. The VNet is the Proxmox ID, not the display name. Use the existing enabled project, its provider in the machine's site, and a free static host address on its per-project EVPN network. The portal checks VNet ownership, pending changes, subnet, pinned node, provider isolation rules and static pool via read-only calls. It does not check the physical wire, per-port firewall, effective traffic or power. A failure leaves the machine assigned without a new address; either correct the request or quarantine it.

A first success returns `201` with the observed gateway. `GET /leases/{id}/network` or an exact POST retry returns the stored receipt, even after retirement; a different binding conflicts. The receipt is historical evidence, **not** proof of current connectivity or ownership. Check the lease state separately.

The address remains held on return, quarantine, disable and when the API flag is turned off. It blocks VNet deletion and subnet changes; provider deletion and operator changes of provider network/connection identity are fenced. VM orphan cleanup cannot release it. Only evidence-backed permanent retirement releases the matching IPAM row, in the same transaction. If ownership cannot be confirmed, retirement fails: reconcile instead of deleting the IPAM row. Do not roll back any API or cleanup worker to a version without these guards while a binding is open.

## Attach and detach the machine

A small VM on the qualified node, the port VM, carries the frames between the machine's wire and the VNet of the project. This needs the [site file](#site-file-wire-and-engine) and the [requirements below](#stage-a-port-vm-requirements). Leave the machine powered off until the port is confirmed open.

1. Run `proxcloud-wire-guard` on the node. It must print `OK`. The portal cannot see the rule on the node, so your evidence for the attach is the record of this check.
2. `POST /leases/{id}/port` with `project_id`, `generation`, the current `revision`, `action: "attach"` and a unique `evidence_ref`. The lease must be `offline_handover_verified` and hold an address. With the [delivery workflow](metal-delivery.md), attach after `prepare_handoff`: a machine that is already `delivered` cannot be attached again. The portal checks project, node qualification, VNet and isolation rules at once and answers `409` with the reason when one fails.
3. `201` means that the wish is recorded, not that the port is open. A background pass starts at once: it clones the port VM, starts it with both links down, checks everything again and then opens the links. Read `GET /leases/{id}/port` until `stage_seen` is `customer` and `verified` is `true`. Then switch the machine on.
4. `action: "detach"` closes the port and keeps the VM, the address and the lease. A detach of a delivered machine is the first step of its return.

| Field of the port | Meaning |
| --- | --- |
| `stage_wanted` | `customer` or `closed`: what you or the ledger decided |
| `stage_seen` | The last stage that was read back from Proxmox: `customer`, `closed`, or `deleted` during a retirement |
| `verified` | `true` only when the last check confirmed `stage_seen`. Never rely on a stage without it |
| `fault` | Why the portal closed the port |
| `network_down` | `true` while the port of a delivered rental should be open and is not confirmed open. Absent otherwise |
| `check_error` | Why the last check confirmed nothing |
| `last_task`, `checked_at`, `node`, `vmid` | The last Proxmox task for this port, the time of the last check, and where the port VM is |
| `lease_revision` | The revision for your next request |

`begin_return`, `quarantine`, a drift report and a return request want the port closed in the same transaction, whatever the port does at that moment. An exact retry of a port request returns the present port with `200`.

Every 30 seconds each API replica looks at the saved ports; one replica works on a port at a time. This also runs while the Metal routes are off, but not with `PROXCLOUD_JOBS_MAINTENANCE_ENABLED=false`. It is a second look, not a protection of the wire: the guard on the node is that.

### What a fault means

- **The port was changed outside the portal.** Another bridge, filter, group or forwarding rule, a stopped or missing port VM (also after a restart of the node), or links that somebody opened or closed. The port is closed and the lease is `quarantined`, with a `port_fault` receipt. There is no way back to an open port: find the cause, then `begin_return`. For a delivered rental, and for a machine that is bound to a Kubernetes cluster, a stop of the port VM alone is no fault: see [when a Proxmox node restarts](metal-delivery.md#when-a-proxmox-node-restarts). A rental also has [a way back from this fault](metal-delivery.md#after-a-port-fault).
- **The project is not enabled.** The port is closed and the lease keeps its state. It opens again after new checks when the project is enabled, unless you detach it.
- **`verified` is `false` with a `check_error`.** Treat the machine as not isolated.
  - *Proxmox did not answer.* Nothing is changed and nothing is released. If you must be sure, isolate the wire at the switch.
  - *A check refused to open the port.* The links stay down. Correct the cause. The portal tries again after five minutes; a new attach request tries at once. When Proxmox gave no usable answer, it tries again on every pass.
  - *The port could not be closed.* The reason names what to repair in Proxmox, see [below](#when-an-operation-is-refused). The portal tries again on every pass.

The API log has an error line for each new fault: `Metal port changed outside the portal` or `Metal port is not verified`.

After a restore or a failover of the portal's database no pass runs and every port shows `verified: false`, until you have [compared and opened Metal again](metal-delivery.md#when-the-engine-or-the-portal-lost-its-database).

The checks of an open port do not repeat the node qualification. Detach the machines of a node before you upgrade its Proxmox packages, then test and qualify it again.

## Stage A port VM requirements

Neither a saved address nor a successful node qualification opens a wire. Only an attach does.

- Reserve the `proxcloud-metal` pool for ports. The provider's project pool prefix must not match that name. Do not move ports into project pools, add them to HA or backup jobs, or clone them. A `pc-metal-` tag does not exempt a project VM from quota or billing.
- Publish a NIC-free Debian 13 template on the pinned node with the QEMU guest agent, Python 3, systemd and `iproute2` (`tc` with `flower` and `mirred`). Use a single `scsi0` system disk on block storage, with at most the generated `ide2` cloud-init drive. Allow 1 vCPU and 512 MiB per port. The VM does not start automatically.
- Give each machine its own untagged access port. Reject tagged input at the switch. Carry its wire VLAN only to the pinned node with the wire guard installed. Set the machine and `wire.mtu` to the tested path MTU; the EVPN zone must support it.

Both virtual links start down. Before opening them the provider checks the live and pending configuration, the project's default security group, the leased IPv4 `/32`, MAC filtering and the guest's forwarding rules in both directions. The guest has no data address. It forwards only IPv4 and ARP for this assignment, not IPv6 or DHCP server traffic. A short wire check reports whether the machine and gateway were seen; it does not prove application access.

The machine is not yet a member of the default security group for rules that name a group as their source. To allow its traffic to a server, use its leased address as the source.

### When an operation is refused

The refusal names the check that failed. A recorded port blocks release of its address until its deletion is verified. A delete can be repeated: once the VM and its disks are gone, the next try releases the port.

- **A configuration change is pending.** The port can be neither opened nor deleted, and an open port VM is stopped. Revert the pending change on the VM's Hardware or Options tab in Proxmox, then try again.
- **The ownership could not be verified.** The provider, pool, node, generation, creation stamp, UUID or disks differ from the saved record. Isolate the wire at the switch and find out what changed. Do not adopt or destroy a VM by number or tag alone.
- **The VM is gone but its storage is not confirmed free.** Look at the volumes named `vm-<number>-…` on the named storage. Remove one only if it belonged to the port, then repeat the delete.
- **Another VM took the number of a deleted port.** Move that VM to another number, for example with a backup and restore, then repeat the delete.
- **An unrecorded clone of an interrupted attach.** A failed attach removes its own clone. Only a stop of the API at the wrong moment, or a failed removal, leaves one. The message gives its number and its name. Remove that VM in Proxmox only if all of these are true:
  - it is in the `proxcloud-metal` pool and has exactly the name in the message, `pc-metal-<lease>-<generation>-<creation stamp>`;
  - it is stopped, unlocked and no task is running on it;
  - it has no network device, or every network device is disconnected (`link_down=1`).

  Then repeat the attach. If one of them is not true, keep the VM and isolate the wire first.

## Optional: compare an offline lease to an Ironic node record

This operator check is for a dedicated Stage A machine expected to be `manageable` and off. It compares **records**, not hardware. It does not deploy, discover a machine, verify a handover, check controller history, or qualify a site's install or cleaning path.

There are two ways to reach the engine. The [site file](#site-file-wire-and-engine) with an `engine` block connects over HTTPS with verified certificates and needs no gateway. The older way is a gateway of your own; the rest of this paragraph is about it. The route is absent unless the Metal ledger is enabled and either the file names an engine or **both** `PROXCLOUD_METAL_IRONIC_SITE` (exact enrolled site) and `PROXCLOUD_METAL_IRONIC_GATEWAY_SOCKET` (absolute Unix socket path) are set. Configure all API replicas consistently. A trusted, site-specific gateway must already exist: protect its socket and parent directory from other writers; forward only the selected node GET to the portal-side API of unmodified Ironic, verify upstream HTTPS with the site's CA, and authenticate with the operator-managed service identity. Do not forward to the conductor-side agent listener. The API has no TCP fallback or environment proxy; it does not provision the gateway. With either way, before using the route, independently map the chassis and node UUID to the lease and require the node name `metal-<machine_id>` in Ironic. A matching name is not physical identity proof.

`POST /leases/{id}/ironic/reconcile` with `project_id`, `machine_id`, `generation`, current `revision`, a canonical lowercase `node_uuid`, and a new opaque `evidence_ref`. No endpoint or observed facts are accepted from the caller. For a current, enabled, nonretired assignment the controller requests selected node fields via `GET /v1/nodes/{uuid}` at microversion `1.93`. It takes no DB locks across the GET and checks the assignment again before committing.

* `201` records the `reconcile_ironic` receipt and advances the ledger revision. `engine_record_only` means the UUID and name matched and the record said manageable, off, not in maintenance, with no target state. It **preserves** the prior lease state, including quarantine. Anything else, including an unavailable gateway or incomplete response, records a bounded reason and **quarantines** the lease. Inspect the receipt state, not the HTTP success code. No remote error text is stored.
* An exact retry returns the original receipt (`200`) without consulting the engine again. A conflicting command or a changed assignment is refused; re-read the lease and receipts before deciding whether to start a fresh observation. A canceled request or database failure may leave no receipt. No background retry runs.
* Read past records from the existing receipts endpoint. Independent identity, power, wire, previous-path and disk evidence is still required for offline transitions. No outcome permits opening a port, starting a machine, releasing an address or reusing a server. This read is not recovery authorization: after a restore of a database use the [comparison of the site](metal-delivery.md#when-the-engine-or-the-portal-lost-its-database).

For an operator-managed installed server, the separate [delivery and return controller](metal-delivery.md) can take ownership of the ledger transitions. It does not enable provisioning or a hardware writer.
