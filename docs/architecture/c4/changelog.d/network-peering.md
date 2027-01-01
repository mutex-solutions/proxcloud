## 2026-12-31: Private network peering and site tunnels

**What changed:** `internal/cloud/peering` stores who asked, what the other side accepted and how far the rules are.
An accepted row is a grant, which the isolation reconciler in `internal/cloud/pve` turns into one `FORWARD ACCEPT`
after it compared the live networks. The minute job `networkPeerings` applies, checks, repairs and withdraws under the
SDN lock. A withdrawal writes a disabled marker rule before the ACCEPT goes, and the clean-up script of the nodes ends
the open connections between the ranges that the marker names. Project teardown confirms the withdrawal at its own
location before it frees a range; the job settles the other location later.

`internal/cloud/peertunnel` joins two Proxmox clusters by a WireGuard fabric between one gateway node of each. It
reads the fabric, the handshakes and the firewall rules live, writes the closing rules under the SDN lock and the lock
of provider saves, and makes the root command and the apply of the operator. Rules go away in an order that a gateway
command running at the same moment can see: first the UDP ACCEPT, then a look at the fabric, then the DROPs.

**Why:** Peering opens agreed ranges without taking the isolation of a site away. The API token gets no right to
change nodes, so an operator runs the gateway command. Reachability of a tunnel, saved firewall rules and the clean-up
of open connections have different checks and are not one guarantee.

**Diagrams updated:** `c1-context.md`, `c2-containers.md` (C2b), `c3-components.md` (C3b), `c4-code.md` (C4.1 and
project teardown).
