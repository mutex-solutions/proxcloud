#!/usr/bin/env python3
"""Proves on two nested Proxmox clusters that connected networks work and that everything else stays closed.

  python3 test/peering-drill/drill.py --config FILE [--part same|sites|all] [--only 4,8] [--lab]

README.md says what the lab needs and what the config holds. It ends with the list of points, and with code 1 when one of
them failed, could not run, or something it made is left."""
import argparse
import collections
import contextlib
import ipaddress
import itertools
import re
import shlex
import sys
import threading
import time

from lab import NODE_PORT, PASS, PORT, PREFIX, TIMER, Failed, Lab, Unrun, load_config, need, plain, together, until

MB = 1 << 20
ROUTE_MARK = 213  # a routing protocol number that nothing else has


# --- the checks that one location and two have in common ---

def before_consent(lab, x, y, own):
    lab.opens(x, own)
    lab.shut(x, y)


def path(lab, x, y, strangers, other):
    """Both ways with the real source address, and nothing beside it."""
    lab.link(x, y)
    for a, b in ((x, y), (y, x)):
        need(lab.opens(a, b)["seen"] == lab.at(a), f"{b} sees the real address of {a}")
    for c in strangers:
        lab.shut(c, x)
        lab.shut(c, y)
    lab.shut(x, other)
    site = lab.net(y)["site"]
    gateway = lab.ssh(site, lab.vm(y)["node"], f"ip -4 -o addr show dev {lab.net(y)['vnet']}").split(" inet ")[1].split("/")[0]
    for host, port in [(gateway, "8006"), *(t.rsplit(":", 1) for t in site["closed"])]:
        # The control is a node itself: a port that nobody serves would prove nothing.
        lab.ssh(site, lab.vm(y)["node"], f"timeout 3 bash -c {shlex.quote(f'</dev/tcp/{host}/{port}')}")
        lab.shut(x, host, port)


def no_transit(lab, x, y, z):
    lab.link(x, y)
    lab.link(y, z)
    lab.opens(x, y)
    lab.opens(y, z)
    lab.shut(x, z)
    lab.end(y, z)


def busy_network(lab, x, y):
    """Two networks without servers, so that only the peering can stand in the way."""
    lab.link(x, y)
    net = lab.net(y)
    row = lab.row(net, lab.net(x))["id"]
    for got in (lab.subnet(net, "ADD_SUBNET"), lab.resource(net["project"], net["id"], "DELETE")):
        need(got.status == 409 and row in got.text, f"a connected network stays as it is: {got.status} {got.text[:200]}")
    lab.end(x, y)
    until(lambda: lab.subnet(net, "ADD_SUBNET").status == 200, 420, "a subnet can be added after the end")
    for name in (x, y):
        lab.drop_net(name)


def ending(lab, x, y, inside):
    """New connections are refused once the rules are gone, and open ones end with the clean-up."""
    sites = [s for s in lab.sites if s in (lab.net(x)["site"], lab.net(y)["site"])]
    nodes = [(s, n) for s in sites for n in s["nodes"]]
    lab.stream("inside", *inside)

    def over(name, since, what):
        until(lambda: lab.age(name, x) > 8, 600, f"the open stream ends ({what})")
        need(lab.age("inside", inside[0]) < 5, "a stream inside the project goes on")
        lab.say(f"      an open stream ended {time.time() - since - 8:.0f} s after the end ({what})")

    lab.link(x, y)
    lab.opens(x, y)
    lab.stream("long", x, y)
    start = time.time()
    lab.end(x, y)
    lab.shut(x, y)
    over("long", start, "the timer's own pass")
    lab.gone(x, y)

    # A peering that lived less than ten seconds. The stream knocks from before the accept, because the nodes take some
    # seconds to read their rules anew. How many is luck, so there are some tries.
    a, b = lab.net(x), lab.net(y)
    for _ in range(4):
        begin = lambda: lab.ask(a, b)
        if a["project"] is not b["project"]:
            row, body = lab.ask(a, b).data["id"], lab.consent(b, a)
            begin = lambda: lab.accept(row, b, a, body=body)
        start = time.time()
        got, opened = together(begin, lambda: lab.guest(x, "stream", "short", lab.at(y))["ok"])
        need(got.status == 200, f"the short peering starts: {got.status} {got.text[:200]}")
        lab.end(x, y, wait=False)
        lived, start = time.time() - start, time.time()
        lab.end(x, y)
        if opened and lived < 10:
            lab.shut(x, y)
            over("short", start, f"it lived {lived:.0f} s")
            lab.gone(x, y)
            break
        lab.gone(x, y)
    else:
        raise Unrun("no stream opened in a peering that lived less than ten seconds")

    lab.alone(sites)
    with timers_off(lab, nodes):
        lab.link(x, y)
        lab.stream("failed", x, y)
        lab.end(x, y)
        start = time.time()
        codes = [lab.cleanup_pass(s, n, fail=True)[0] for s, n in nodes]
        need(any(codes), "a pass that could not end a connection says so")
        need(lab.age("failed", x) < 8, "the stream is still open after the failed pass")
        need(not any([lab.cleanup_pass(s, n)[0] for s, n in nodes]), "the next pass works")
        over("failed", start, "the second pass, after a failed one")
    lab.gone(x, y)


@contextlib.contextmanager
def timers_off(lab, nodes):
    """Stops the timer of the clean-up script on the nodes for a while, and lets a pass that runs already come to its end:
    of two at the same moment one can fail. A timer that was stopped before stays so."""
    with contextlib.ExitStack() as timers:
        for s, n in nodes:
            if lab.ssh(s, n, f"systemctl is-active {TIMER} || true").strip() == "active":
                timers.enter_context(lab.restored(f"the timer on {n}", lambda s=s, n=n: lab.ssh(s, n, f"systemctl start {TIMER}; systemctl is-active {TIMER}")))
                lab.ssh(s, n, f"systemctl stop {TIMER}; systemctl start {PASS} || true")  # start waits for a pass that runs
        yield


@contextlib.contextmanager
def edited_default(lab, name):
    """The default group of a network's project without the rule that lets the location's pool in."""
    net = lab.net(name)
    pool, group = lab.pool(net["site"]), lab.group(net["project"], net["site"])
    rule = next((r for r in group["data"]["securityGroup"]["security_group_rules"] if r["remote_ip_prefix"] == pool), None)
    if not rule:
        raise Unrun("the default group has no rule for the pool")
    lab.group_rule(group, net["project"], "DELETE_RULE", ruleId=rule["id"])
    try:
        yield
    finally:
        lab.group_rule(group, net["project"], "ADD_RULE", direction="ingress", remoteIpPrefix=pool)


@contextlib.contextmanager
def other_pool(lab, site):
    """Yields a save of half the location's pool, and puts the pool back whatever that save did."""
    pool, network = lab.pool(site), lab.service(site)["config"]["network"]
    base, _, bits = pool.partition("/")

    def save(value):
        return lab.call("PUT", f"/admin/service/{site['service']}/update", {"config": {"network": {**network, "cidrPool": value}}})

    def back():
        until(lambda: lab.pool(site) == pool or save(pool) and lab.pool(site) == pool, 120, "the pool is as before")
    with lab.restored(f"the pool of {site['service']}", back):
        yield lambda: save(f"{base}/{int(bits) + 1}")


# --- one location ---

def switched_off(lab):
    site, a, b = lab.sites[0], lab.net("a1"), lab.net("b1")
    need(not lab.view(site)["enabled"], "peering is off at the start")
    features = lab.ok("GET", f"/init/{a['project']['id']}", who=lab.session("A"))["features"][site["service"]]
    need("networkPeering" not in features, "/init does not mention it")
    need(lab.peerings(a).status == 404 and lab.ask(a, b).status == 404, "the routes answer 404")
    try:
        lab.hook("old")
        lab.answers()
        lab.sync()
        before = plain(lab.rules(site))
    finally:
        lab.hook("new")
        lab.answers()
    lab.sync()
    need(plain(lab.rules(site)) == before, "the upgrade changes no firewall rule")
    lab.vm("a2")
    lab.stream("rebuild", "a1", "a2")
    rebuild, passes, trouble = threading.Event(), 0, []

    def change():
        try:
            lab.touch(lab.net("a2"))
        except Exception as e:
            trouble.append(e)
        finally:
            rebuild.set()
    worker = threading.Thread(target=change)
    with timers_off(lab, [(site, node) for node in site["nodes"]]):
        worker.start()
        while not rebuild.is_set():
            for node in site["nodes"]:
                code, calls = lab.cleanup_pass(site, node)
                passes += 1
                need(code == 0, f"the clean-up script on {node} works during the rebuild: it ended with {code}")
                need(not calls, f"the clean-up script on {node} ends no connection: {calls}")
        worker.join()
    need(not trouble, f"the isolation rules are rebuilt: {trouble}")
    need(passes, "the clean-up script ran during the rebuild")
    need(lab.age("rebuild", "a1") < 5, "the stream inside the project goes on")
    lab.switch(site)


def consent_closed(lab):
    before_consent(lab, "a1", "b1", "a2")


def two_projects(lab):
    """Each side with a session of its own: A, B and C are three people, and none is a member of another's organization."""
    a, b, c = lab.net("a1"), lab.net("b1"), lab.net("c1")
    for who, net in (("A", b), ("B", a), ("C", a), ("C", b)):
        need(lab.peerings(net, who=lab.session(who)).status == 404, f"{who} is a stranger to the project of {net['name']}")
    got = lab.ask(a, b, who=lab.session("A"))
    need(got.status == 202 and got.data["status"] == "waiting" and len(got.data["peer"]) == 2, f"the request waits and tells nothing of the other side: {got.status}")
    row = got.data["id"]
    lab.shut("a1", "b1")
    seen = lab.row(b, a, who=lab.session("B"))
    need(seen and seen["direction"] == "incoming" and seen["peer"]["cidrs"] == lab.cidrs(a), "B sees who asks and for which ranges")
    need(lab.peerings(c, who=lab.session("C")).data["items"] == [], "C sees nothing")
    for net in (c, a, b):
        for method, suffix in (("POST", "/accept"), ("POST", "/reject"), ("DELETE", "")):
            got = lab.call(method, f"/project/{net['project']['id']}/network-peerings/{row}{suffix}", lab.consent(b, a) if suffix == "/accept" else None, who=lab.session("C"))
            need(got.status == 404, f"C gets 404 for {method} {suffix} in the project of {net['name']}: {got.status}")
    need(lab.accept(row, a, b, who=lab.session("A")).status == 404, "A cannot accept its own request")
    need(lab.accept(row, b, a, who=lab.session("A")).status == 404, "A cannot accept for B")
    looked = lab.consent(b, a)
    need(lab.subnet(b, "ADD_SUBNET").status == 200, "a waiting request blocks nothing")
    need(lab.accept(row, b, a, body=looked, who=lab.session("B")).status == 409, "what changed after the look is not accepted")
    lab.shut("a1", "b1")
    need(lab.accept(row, b, a, who=lab.session("B")).status == 200, "B looks again and accepts")
    lab.status(a, b, "connected")
    lab.opens("a1", "b1")


def one_person(lab):
    a, d, e = lab.net("a3"), lab.net("d1"), lab.net("d2")
    got = lab.ask(a, e, who=lab.config["person"]["access_token"])
    need(got.status == 202 and got.data["status"] == "waiting", f"an access token waits for the other side: {got.status}")
    got = lab.ask(a, d, who=lab.session())
    need(got.status == 200 and got.data["status"] != "waiting", f"a signed-in person connects both at once: {got.status} {got.text[:200]}")
    lab.status(a, d, "connected")
    lab.end("a3", "d1")
    lab.end("a3", "d2")


def path_same(lab):
    path(lab, "a1", "b1", ["c1"], "b2")


def transit_same(lab):
    no_transit(lab, "a1", "b1", "c1")


def groups_same(lab):
    lab.link("a1", "b1")
    lab.opens("a1", "b1")
    with edited_default(lab, "b1"):
        lab.closes("a1", "b1")
    lab.opens("a1", "b1")


def kube_same(lab):
    kube = lab.cluster()
    lab.link("a8", "b1")
    lab.opens("b1", kube["node"], NODE_PORT)
    need(lab.pod_reaches(kube["pod"], 8080), "the pod answers inside its cluster")
    lab.shut("b1", kube["pod"], 8080)


def busy_same(lab):
    busy_network(lab, "a7", "b7")


def ending_same(lab):
    ending(lab, "a1", "b1", ("a1", "a2"))


def races(lab):
    site, a, b = lab.sites[0], lab.net("a9"), lab.net("b9")
    row, body = lab.ask(a, b).data["id"], lab.consent(b, a)
    codes = sorted(g.status for g in together(*(lambda r=r: lab.accept(row, b, a, replica=r, body=body) for r in (0, 1))))
    need(codes[0] == 200 and codes[1] in (200, 409), f"two accepts at the same time: {codes}")
    lab.status(a, b, "connected")
    need(len(lab.joins(site, [a["cidr"]], [b["cidr"]])) == 1, "one rule joins the two")
    together(*(lambda r=r: lab.end("a9", "b9", replica=r) for r in (0, 1)))

    h = lab.net("h1")
    # Each change, and whether an accepted peering and the change exclude each other.
    for name, change, excludes in (
            ("a pool change", None, True),
            ("the switch", lambda: lab.peering(site, "PUT", body={"enabled": False}), True),
            ("a suspension", lambda: lab.call("POST", f"/admin/project/{h['project']['id']}/DISABLED"), False)):
        lab.end_own()  # with another live peering the change would always lose
        until(lambda: lab.view(site)["livePeerings"] == 0, 420, "no peering is live")
        row, body = lab.ask(a, h).data["id"], lab.consent(h, a)
        try:
            with other_pool(lab, site) as halve:
                accepted, changed = together(lambda: lab.accept(row, h, a, body=body), change or halve)
                need(accepted.status in (200, 404, 409), f"accept against {name}: {accepted.status}")  # 404 once it is switched off
                need(changed.status in (200, 409), f"{name} against accept: {changed.status} {changed.text[:200]}")
                need(not (excludes and accepted.status == changed.status == 200), f"accept and {name} did not both win")
                need(200 in (accepted.status, changed.status), f"accept or {name} won")
                if accepted.status != 200:
                    need(not lab.joins(site, [a["cidr"]], [h["cidr"]]), "a refused accept opens nothing")
        finally:
            enable(lab, h["project"])
            lab.switch(site)
        lab.end("a9", "h1")
    takeover(lab)


def takeover(lab):
    """Replica 0 takes the accept and is stopped before the rules are confirmed; replica 1 finishes. How fast replica 0 is
    is luck, so there are some tries, and only one that caught it in the middle counts."""
    a, b = lab.net("a10"), lab.net("b10")
    for _ in range(6):
        row, body = lab.ask(a, b).data["id"], lab.consent(b, a)

        def accept():
            with contextlib.suppress(Unrun):  # its replica goes away in the middle
                lab.accept(row, b, a, replica=0, body=body)

        def state():
            return (lab.row(a, b, replica=1) or {}).get("status", "waiting")
        try:
            worker = threading.Thread(target=accept)
            worker.start()
            until(lambda: state() != "waiting", 60, "the peering is accepted", every=0.05)
            lab.hook("stop_replica")
            caught = state() == "connecting"  # asked when replica 0 is gone: what is open now, it can no longer finish
            try:
                lab.call("GET", "/admin/service/" + lab.sites[0]["service"], replica=0)
            except Unrun:
                pass
            else:
                raise Unrun("replica 0 still answers after the hook stop_replica")
            worker.join()
            if caught:
                lab.status(a, b, "connected", replica=1)
        finally:
            lab.hook("start_replica")
            lab.answers()
        lab.end("a10", "b10")
        if caught:
            return
        lab.gone("a10", "b10")
    raise Unrun("replica 0 had always finished before it was stopped, so no other one had to take over")


def suspended(lab):
    kube, a = lab.cluster(), lab.project("A")
    lab.link("a8", "b1")
    lab.opens("b1", kube["node"], NODE_PORT)
    b4, a4 = lab.net("b4"), lab.net("a4")
    row, body = lab.ask(b4, a4).data["id"], lab.consent(a4, b4)
    try:
        lab.ok("POST", f"/admin/project/{a['id']}/DISABLED")
        got = lab.accept(row, a4, b4, body=body)
        need(got.status == 409, f"a suspended project cannot accept: {got.status}")
        lab.opens("b1", kube["node"], NODE_PORT)
        lab.end("a8", "b1")
        lab.closes("b1", kube["node"], NODE_PORT)
    finally:
        enable(lab, a)
    lab.end("b4", "a4")


def enable(lab, project):
    if lab.ok("GET", "/admin/project/" + project["id"])["status"] != "ENABLED":
        lab.ok("POST", f"/admin/project/{project['id']}/ENABLED")
    until(lambda: lab.ok("GET", "/admin/project/" + project["id"])["status"] == "ENABLED", 60, "the project is active again")


def deleted_project(lab):
    site, a, e = lab.sites[0], lab.net("a1"), lab.net("e1")
    lab.link("a1", "e1")
    saved = e["cidr"].replace("/", "-")
    lab.ok("DELETE", f"/admin/project/{e['project']['id']}/now")

    def freed():
        # The ranges first and the rules second: a rule seen now was there when its range was free.
        taken = any(saved in lab.ssh(site, n, "cat /etc/pve/sdn/subnets.cfg") for n in list(site["nodes"])[:1])
        joined = lab.joins(site, [a["cidr"]], [e["cidr"]])
        need(taken or not joined, "no rule joins A with the range once it is free")
        return not taken
    until(freed, 2700, "the range of the deleted project is free", every=1)
    del lab.nets["e1"]  # the range is F's from here on, and point 12 counts each range for its owner
    lab.net("f1", cidr=e["cidr"])
    lab.opens("f2", "f1")
    lab.shut("a1", "f1")


def going_back(lab):
    lab.cluster()
    a, b, site = lab.project("A"), lab.net("b5"), lab.sites[0]
    lab.link("a8", "b5")
    ranges = {}
    for net in lab.nets.values():
        if net["site"] is site:
            ranges.setdefault(net["project"]["id"], []).append(net["cidr"])
    try:
        lab.ok("POST", f"/admin/project/{a['id']}/DISABLED")
        lab.drain([site])
        for (p, r), (q, t) in itertools.combinations(ranges.items(), 2):
            need(not lab.joins(site, r, t), f"no rule joins projects {p} and {q} after the drain")
        with lab.sync_held():  # until the last look: the first sync of the older version would hide what it finds
            lab.hook("old")
            # The range of B's network changes hands at once.
            until(lambda: lab.resource(b["project"], b["id"], "DELETE").status in (200, 202, 204), 300, "B's network is deleted with the older version", every=1)
            del lab.nets["b5"]
            lab.net("c5", cidr=b["cidr"])
            lab.opens("c1", "c5")
            need(not lab.pod_reaches(lab.at("c5"), PORT), "the Kubernetes of the suspended A does not reach C")
    finally:
        lab.hook("new")
        lab.answers()
        enable(lab, a)
        lab.switch(site)
    need(all(i["status"] == "removing" for i in lab.peerings(lab.net("a8")).data["items"]), "nothing comes back by itself")
    lab.link("a1", "b1")
    lab.opens("a1", "b1")


def breaks(lab, site, vm):
    """The three ways in which a location does not enforce its rules: (name, command, undo, whether it is undone)."""
    node, file = list(site["nodes"])[-1], f"/etc/pve/firewall/{vm['vmid']}.fw"
    host = f"/nodes/{node}/firewall"
    return node, (
        ("a node on the legacy firewall", f"pvesh set {host}/options --nftables 0", f"pvesh set {host}/options --nftables 1",
         f"pvesh get {host}/options --output-format json | grep -q '\"nftables\":1'"),
        ("a VM that names a missing group", f"echo 'GROUP peerdrill-missing' >> {file}",
         f"t=$(mktemp) && grep -v peerdrill-missing {file} > $t && cat $t > {file}; rm -f $t", f"! grep -q peerdrill-missing {file}"),
        ("a FORWARD ACCEPT of a node", f"pvesh create {host}/rules --type forward --action ACCEPT --enable 1 --comment peerdrill",
         f"""pvesh get {host}/rules --output-format json | perl -MJSON::PP -e 'print "$_->{{pos}}\\n" for reverse grep {{ ($_->{{comment}} // "") =~ /^peerdrill/ }} @{{decode_json(join "", <STDIN>)}}' | while read p; do pvesh delete {host}/rules/$p; done""",
         f"! pvesh get {host}/rules --output-format json | grep -q peerdrill"))


@contextlib.contextmanager
def broken(lab, site, node, how, undo, undone):
    def repair():
        lab.ssh(site, node, undo, check=False)
        lab.ssh(site, node, undone)
        lab.sync()
    lab.ssh(site, node, undone)  # else the repair would change what the drill did not do
    with lab.restored(f"the firewall on {node}", repair):
        lab.ssh(site, node, how)
        lab.sync()  # the portal looks at the firewall anew
        yield


def not_enforced(lab):
    site = lab.sites[0]
    lab.link("a1", "b1")
    node, ways = breaks(lab, site, lab.vm("b2"))
    for what, *way in ways:
        lab.link("a11", "b11")
        a, b = lab.net("a12"), lab.net("b12")
        row, body = lab.ask(a, b).data["id"], lab.consent(b, a)
        with broken(lab, site, node, *way):
            need(lab.accept(row, b, a, body=body).status == 409, f"{what}: accept is refused")
            lab.status(lab.net("a1"), lab.net("b1"), "unconfirmed")
            lab.end("a11", "b11", wait=False)
            time.sleep(130)  # two passes of the job
            need((lab.row(lab.net("a11"), lab.net("b11")) or {}).get("status") == "removing", f"{what}: the end is not confirmed")
            n = lab.net("b11")
            need(lab.resource(n["project"], n["id"], "DELETE").status == 409, f"{what}: the range is not freed")
        lab.status(lab.net("a1"), lab.net("b1"), "connected")
        need(lab.accept(row, b, a, body=body).status == 200, f"{what}: accept works after the repair")
        lab.gone("a11", "b11")
        lab.end("a12", "b12")
        lab.gone("a12", "b12")


# --- two locations ---

def staged_tunnel(lab):
    sites = lab.sites[:2]
    for site in sites:
        if there := "a gateway" if lab.view(site)["gateway"] else lab.remains(site):
            raise Unrun(f"{site['service']} has something of a tunnel already, so this moment is over: {there[:200]}")
    for site in sites:
        lab.switch(site)
        got = lab.set_gateway(site)
        need(got.status == 200, f"{site['service']} takes the gateway: {got.status} {got.text[:200]}")
    # The servers let each other in from now on, so what stays closed is closed by the tunnel's own rules.
    x, y = "a13", "a13x"
    for name in (x, y):
        lab.vm(name)
    lab.allow(x, y)
    lab.allow(y, x)
    lab.commands(sites)
    for name in ("a2", "a2x"):  # a customer's change, and no Apply of the operator
        lab.touch(lab.net(name))
    for site in sites:
        until(lambda: lab.ssh(site, lab.gateway(site), "wg show pcwan latest-handshakes | awk '$2 > 0'").strip(), 180, "the customer's apply brings the tunnel up")
    # All of it is in place, so the rules alone keep it closed. From here on no command and no Apply: the same tunnel has to
    # carry the connection after the consent.
    lab.tunnel_is("connected")
    for site, other in (sites, sites[::-1]):
        until(lambda: lab.carries(site, other), 60, f"{lab.gateway(site)} sends the other location's range into the tunnel")
    lab.shut(x, y)
    lab.shut(y, x)
    lab.link(x, y)
    lab.opens(x, y)
    lab.opens(y, x)
    lab.end(x, y)


def one_project(lab):
    lab.tunnel()
    before_consent(lab, "a1", "a1x", "a2")
    got = lab.ask(lab.net("a1"), lab.net("a2"))
    need(got.status == 409 and "Already connected" in got.text, f"two networks of one project at one location: {got.status} {got.text[:200]}")
    got = lab.ask(lab.net("a1"), lab.net("a1x"))
    need(got.status == 200 and got.data["status"] != "waiting", f"one project needs no accept: {got.status} {got.text[:200]}")
    lab.status(lab.net("a1"), lab.net("a1x"), "connected")
    far(lab)


def far(lab, x="a1", y="a1x"):
    """A working connection between the locations, with the rule that each side needs."""
    lab.tunnel()
    lab.link(x, y)
    lab.allow(x, y)
    lab.allow(y, x)
    lab.opens(x, y)
    lab.opens(y, x)


def two_sites(lab):
    lab.tunnel()
    for x, y, other in (("a1", "a1x", "a2x"), ("a1", "b1x", "b2x")):
        lab.forbid(x, y)  # an earlier point can have opened the groups
        lab.forbid(y, x)
        lab.end(x, y)
        lab.closes(x, y)
        before_consent(lab, x, y, "a2")
        lab.link(x, y)
        lab.shut(x, y)
        lab.shut(y, x)
        lab.allow(y, x)
        lab.opens(x, y)  # so the connection works, and what is closed now is closed by the unchanged group
        lab.shut(y, x)
        far(lab, x, y)
        path(lab, x, y, ["c1", "c1x"], other)
        lab.allow("c1", y)
        no_transit(lab, x, y, "c1")
        with edited_default(lab, y):  # the rule for the peer's range is enough between locations
            lab.opens(x, y)
        busy_network(lab, "a7", y[0] + "7x")
        ending(lab, x, y, ("a1", "a2"))


def kube_sites(lab):
    kube = lab.cluster()
    lab.tunnel()
    lab.link("a8", "b1x")
    lab.shut("b1x", kube["node"], NODE_PORT)
    lab.allow("a8", "b1x", group=kube["group"])
    lab.opens("b1x", kube["node"], NODE_PORT)
    lab.shut("b1x", kube["pod"], 8080)


def command_refused(lab):
    site = lab.sites[0]
    far(lab)
    lab.command(site)
    node, ways = breaks(lab, site, lab.vm("a2"))
    for what, *way in ways:
        with broken(lab, site, node, *way):
            got = lab.peering(site, "POST", "/command")
            need(got.status == 409 and "script" not in (got.data or {}), f"{what}: there is no command: {got.status}")
        lab.command(site)
    lab.opens("a1", "a1x")


def wire(lab):
    here, there = lab.sites[:2]
    far(lab)
    lab.stream("wire", "a1", "a1x")
    ports = " or ".join(f"udp port {s['gateway'].get('port', 51820)}" for s in (here, there))
    with lab.capture(here, lab.gateway(here), f"not arp and ({ports} or host {there['gateway']['address']} or net {lab.pool(there)})") as got:
        need(lab.guest("a1", "bulk", lab.at("a1x"), MB)["ok"], "data passes during the capture")
        time.sleep(5)
    other = [line for line in got["lines"] if line.split()[1:2] and line.split()[1] in here["uplink"]]
    numbers = {str(s["gateway"].get("port", 51820)) for s in (here, there)}
    need(other, "the capture saw the WAN side")
    for line in other:
        need(" UDP," in line and any(re.search(rf"\.{n}[ :]", line) for n in numbers), "only UDP on the tunnel's port is on the WAN side")
    marks = dict(line.split() for line in got["marks"].splitlines())
    need("pcwan" in marks, "the capture can see the clear text: it is on pcwan")
    need(not set(marks) & set(here["uplink"]), "no clear text is on the WAN side")


def big_data(lab):
    far(lab)
    need(lab.guest("a1", "bulk", lab.at("a1x"), 1024 * MB, timeout=1800)["ok"], "1 GB arrives unchanged both ways")
    got = lab.guest("a1", "udp", lab.at("a1x"), 1400)
    need(got["ok"] and got["mtu"] <= 1420, f"a UDP packet that is too large gets an answer: {got}")


def blocked(lab):
    far(lab)
    lab.link("a1", "b1")
    try:
        lab.hook("block")
        lab.tunnel_is("no_answer")
        lab.status(lab.net("a1"), lab.net("a1x"), "tunnel_down")
        got = lab.ask(lab.net("a3"), lab.net("a3x"))
        need(got.status == 409, f"a new connection is refused: {got.status}")
        lab.opens("a1", "b1")
    finally:
        lab.hook("unblock")
    lab.tunnel_is("connected")
    lab.status(lab.net("a1"), lab.net("a1x"), "connected")
    lab.opens("a1", "a1x")


def guard(lab):
    here, there = lab.sites[:2]
    gw, sources = lab.gateway(here), ("a1", "a2")
    for x in sources:
        far(lab, x, "a1x")
    remote, target = lab.pool(there), lab.at("a1x")
    if all(lab.vm(x)["node"] == gw for x in sources):
        raise Unrun("no server is on another node than the gateway, so nothing is sent while it restarts")
    via = re.search(r"default via (\S+) dev (\S+)", lab.ssh(here, gw, "ip -4 route show default"))
    need(via, "the gateway node has a default route")
    hop = f"via {via[1]} dev {via[2]}"

    def quiet(what, pool, address, change, undo):
        with lab.capture(here, gw, f"net {pool}") as got, lab.restored(f"{gw} after: {what}", lambda: lab.ssh(here, gw, undo)):
            lab.ssh(here, gw, change)
            for _ in range(3):
                for x in sources:
                    lab.guest(x, "tcp", address, PORT)
                    lab.guest(x, "ping", address)
        need(got["lines"], f"{what}: the packets reached the gateway node")
        need(not lab.outward(here, got["lines"]), f"{what}: no packet to the other location leaves by the uplink")

    down, up = "ifdown pcwan", "ifup pcwan"
    quiet("pcwan is down", remote, target, down, up)
    # The mark tells the drill's routes from a route that was there already, also from one that is equal otherwise.
    mine = f"table main proto {ROUTE_MARK}"
    none = f'test -z "$(ip -4 route show {mine})"'
    lab.ssh(here, gw, none)
    quiet("a more specific route", remote, target, f"ip route add {target}/32 {hop} proto {ROUTE_MARK}", f"ip -4 route flush {mine}; {none}")
    quiet("a better route", remote, target, f"ip route prepend {remote} {hop} proto {ROUTE_MARK}", f"ip -4 route flush {mine}; {none}")
    lab.tunnel_is("connected")
    lab.opens("a1", "a1x")

    unit = f"{lab.run}-capture.service"
    file = f"/etc/systemd/system/{unit}"
    lab.ssh(here, gw, f"test ! -e {file}")
    boot = lab.folder(here, gw)
    with lab.restored(f"{unit} on {gw}", lambda: lab.ssh(here, gw, f"systemctl disable --now {unit} 2>/dev/null; rm -rf {file} {boot}; systemctl daemon-reload; test ! -e {file}")):
        lab.ssh(here, gw, f"cat > {file} && systemctl daemon-reload && systemctl enable {unit}", stdin=f"""[Unit]
DefaultDependencies=no
After=local-fs.target
Before=network-pre.target proxcloud-peering.service
[Service]
ExecStart=/usr/bin/tcpdump -Z root -i any -U -w {boot}/pcap net {remote}
[Install]
WantedBy=sysinit.target
""")
        stop = threading.Event()
        source = next(x for x in sources if lab.vm(x)["node"] != gw)

        def send():
            while not stop.is_set():
                with contextlib.suppress(Unrun):
                    lab.guest(source, "ping", target)
        worker = threading.Thread(target=send)
        worker.start()
        try:
            lab.reboot(here, gw)
            lab.tunnel_is("connected", since=time.time())
        finally:
            stop.set()
            worker.join()
        lines = lab.ssh(here, gw, f"systemctl stop {unit}; tcpdump -nn -r {boot}/pcap 2>/dev/null").splitlines()
        need(lines, "packets reached the gateway node after its restart")
        need(not lab.outward(here, lines), "after a restart no packet to the other location leaves by the uplink")
    lab.opens("a1", "a1x")

    if len(lab.sites) < 3:
        raise Unrun("the config has no third location")
    third = lab.sites[2]
    try:
        lab.switch(third)
        need(lab.set_gateway(third).status == 200, "the third location takes the gateway")
        lab.commands(lab.sites)
        for site in lab.sites:
            lab.apply(site)
        lab.tunnel_is("connected", pair=(here, third))
        pool = lab.pool(third)
        quiet("the pool of a third location", pool, str(ipaddress.ip_network(pool)[1]), down, up)
    finally:
        without_third(lab, third)
    lab.tunnel_is("connected")
    lab.opens("a1", "a1x")


def without_third(lab, third):
    if third in lab.gateways_made:
        lab.remove_tunnel(third)
        for site in lab.sites[:2]:
            lab.command(site)
            lab.apply(site)
            lab.command(site)  # the guard gives up the range that no peer has any more


def restarted(lab):
    far(lab)
    site = lab.sites[0]
    key = lab.view(site)["publicKey"]
    need(key, "the gateway has a key")
    lab.reboot(site, lab.gateway(site))
    lab.tunnel_is("connected", since=time.time())
    for name in ("a3", "a3x"):
        lab.touch(lab.net(name))
    lab.tunnel_is("connected", since=time.time())
    lab.opens("a1", "a1x", wait=600)
    need(lab.view(site)["publicKey"] == key, "the key is the same")


def nat(lab):
    far(lab)
    try:
        start = time.time()
        lab.hook("nat_one")
        lab.tunnel_is("connected", since=start)
        lab.opens("a1", "a1x")
        lab.hook("nat_both")
        lab.tunnel_is("no_answer")
    finally:
        lab.hook("nat_off")
    lab.tunnel_is("connected")
    lab.opens("a1", "a1x")


def second_off(lab):
    far(lab, "a1", "b1x")
    here, g = lab.sites[0], lab.net("g1")
    lab.link("g1", "b1x")
    a, b = lab.net("a1"), lab.net("b1x")
    try:
        lab.hook("site2_off")
        lab.end("a1", "b1x", wait=False)
        until(lambda: not lab.joins(here, [a["cidr"]], [b["cidr"]]), 240, "the end closes the first location")
        lab.ok("DELETE", f"/admin/project/{g['project']['id']}/now")
        until(lambda: lab.deleted(g["project"]), 2700, "a project of the first location is deleted", every=10)
        need((lab.row(a, b) or {}).get("status") == "removing", "the row waits for the second location")
    finally:
        lab.hook("site2_on")
        there = lab.sites[1]
        lab.start_servers(there, there["nodes"])
    lab.gone("a1", "b1x", wait=900)
    lab.tunnel_is("connected", since=time.time())


def third_overlap(lab):
    far(lab)
    if len(lab.sites) < 3:
        raise Unrun("the config has no third location")
    here, there, third = lab.sites
    pool, mine = lab.pool(third), lab.pool(there)

    def store(value):
        need(re.fullmatch(r"[\w-]+", third["service"]) and re.fullmatch(r"[\d./]+", value), "the values fit into the statement")
        lab.hook("sql", stdin=f"""UPDATE "externalService" SET doc = jsonb_set(doc, '{{config,network,cidrPool}}', '"{value}"') WHERE id = '{third['service']}';\n""")
        until(lambda: lab.pool(third) == value, 60, "the stored pool is read")
    before = [plain(lab.rules(s)) for s in lab.sites]
    with lab.restored(f"the pool of {third['service']}", lambda: store(pool)):
        store(mine)
        try:
            lab.switch(third)
            got = lab.set_gateway(third)
            need(got.status == 409, f"the gateway of an overlapping location is refused: {got.status}")
            time.sleep(70)  # one pass of the repair
            need([plain(lab.rules(s)) for s in lab.sites] == before, "nothing is written for that pair")
            lab.opens("a1", "a1x")
        finally:
            if third in lab.gateways_made:
                lab.remove_tunnel(third)

    gw, zone = lab.gateway(here), lab.service(here)["config"]["network"]["defaultZone"]
    second = next((n for n in here["nodes"] if n != gw), None)
    if not second:
        raise Unrun("the first location has one node, so there is no second exit node to add")

    def exits(nodes):
        lab.ssh(here, gw, f"pvesh set /cluster/sdn/zones/{shlex.quote(zone)} --exitnodes {nodes} && pvesh set /cluster/sdn", timeout=600)

    def one_exit():
        exits(gw)
        need(lab.pve(here, "/cluster/sdn/zones/" + zone)["exitnodes"] == gw, "the exit node is as before")
    with lab.restored(f"the exit node of {here['service']}", one_exit):
        exits(f"{gw},{second}")
        until(lambda: not lab.joins(here, [lab.net("a1")["cidr"]], [lab.net("a1x")["cidr"]]), 130, "a second exit node stops the connections within two passes")
        lab.shut("a1", "a1x")
    lab.status(lab.net("a1"), lab.net("a1x"), "connected")
    lab.opens("a1", "a1x")


def removal(lab):
    far(lab)
    here, there = sites = lab.sites[:2]
    port = here["gateway"].get("port", 51820)
    with other_pool(lab, here) as halve:
        for what, change in (("the pool", halve), ("the gateway", lambda: lab.set_gateway(here, port + 1)),
                             ("the provider", lambda: lab.call("DELETE", "/admin/service/" + here["service"]))):  # the drill's projects hold it too
            got = change()
            need(got.status == 409, f"{what} stays while the tunnel is there: {got.status} {got.text[:200]}")

    def both():
        for site in sites:
            lab.guarded(site)
    both()
    # Change: end the connections, take the tunnel away, set another port, connect again.
    lab.drain([here], "locations")
    both()
    lab.remove_tunnel(here, after=both)
    need(lab.set_gateway(here, port + 1).status == 200, "the gateway takes other values now")
    lab.commands(sites)
    both()
    for site in sites:
        lab.apply(site)
        both()
    lab.tunnel_is("connected")
    lab.gone("a1", "a1x")
    far(lab)
    for site in sites:
        lab.remove_tunnel(site, after=both)
    for site in sites:
        need(not any(r.get("comment", "").startswith("proxcloud:tunnel:") for r in lab.rules(site)), "no rule of the tunnel is left")
        left = lab.remains(site)
        need(not left, f"nothing is left of the tunnel: {left[:200]}")


# --- the table ---

# alone: the point changes or drains a whole provider, so it runs only where nobody else is.
# hooks: all commands of the lab that it needs, also those that put the lab back. Without them it does not start.
Point = collections.namedtuple("Point", "id release part what control run alone hooks", defaults=(False, ()))
SAME, SITES = "same", "sites"
# In the order in which they run: 20 needs the moment before the first Apply, 24 takes the tunnel away. A control is the
# probe that must have the other result; "none: ..." says why a point has none.
POINTS = [
    Point("1", True, SAME, "switched off, nothing shows and nothing changes", "none: the other points show the same routes switched on", switched_off, True, ("old", "new")),
    Point("2", False, SAME, "before consent A does not reach B", "A reaches its own second network", consent_closed),
    Point("3a", False, SAME, "two projects: B accepts exactly what it saw", "A reaches B after the accept", two_projects),
    Point("3c", False, SAME, "one person with both projects: a session connects at once", "an access token waits", one_person),
    Point("4", True, SAME, "after the accept A and B reach each other", "C, B's other network, B's node and the platform stay closed", path_same),
    Point("5", False, SAME, "A-B and B-C do not connect A and C", "A and B, and B and C do", transit_same),
    Point("6a", False, SAME, "an unchanged default group is open at once", "closed after the group is edited", groups_same),
    Point("6b", False, SAME, "Kubernetes: the node port is open at once", "the pod address is closed, and answers inside", kube_same),
    Point("7", False, SAME, "a connected network cannot change", "it can after the end", busy_same),
    Point("8", True, SAME, "the end stops new and open connections", "a stream inside A goes on", ending_same, True),
    Point("9", False, SAME, "changes at the same moment and a stopped replica", "none: each race has one winner, and the rules are counted", races, True, ("stop_replica", "start_replica")),
    Point("10", False, SAME, "a suspended project can end and not accept", "its Kubernetes is open until the end", suspended),
    Point("11", True, SAME, "a deleted project's range opens nothing to its next owner", "the new owner reaches it", deleted_project),
    Point("12", True, SAME, "going back to the older version, with A suspended", "the new owner of the range reaches it, and the pod reaches its own cluster", going_back, True, ("old", "new", "sql")),
    Point("13", True, SAME, "a location that does not enforce its rules", "all goes on after the repair", not_enforced, True),
    Point("20", True, SITES, "a customer's apply before the operator's opens nothing", "the same tunnel carries the connection after the consent", staged_tunnel),
    Point("3b", False, SITES, "one project at two locations connects at once", "refused at one location: connected already", one_project),
    Point("14", True, SITES, "points 2 and 4 to 8 between two locations, for one project and for two", "as at one location", two_sites, True),
    Point("6b-sites", True, SITES, "Kubernetes from another location: closed until its group has a rule", "the node port is open with the rule", kube_sites),
    Point("13-sites", True, SITES, "no command while the rules are not enforced", "the command works before and after", command_refused, True),
    Point("15", True, SITES, "the WAN side shows only UDP on the port", "the clear text is seen on pcwan", wire),
    Point("16", False, SITES, "1 GB each way, and an answer to UDP that is too large", "none: the checksum is the proof", big_data),
    Point("17", False, SITES, "a blocked UDP port: no answer, and back by itself", "a peering at one location goes on", blocked, True, ("block", "unblock")),
    Point("18", True, SITES, "the guard: nothing leaves by the uplink", "the capture sees the packets arrive", guard, True),
    Point("19", True, SITES, "the tunnel comes back with the same key", "none: the key is compared with itself", restarted, True),
    Point("21", False, SITES, "one side behind NAT works", "both sides behind NAT: no answer", nat, True, ("nat_one", "nat_both", "nat_off")),
    Point("22", False, SITES, "the second cluster is off: the first one finishes", "the row goes when it is back", second_off, True, ("site2_off", "site2_on")),
    Point("23", True, SITES, "a third location that overlaps, and a second exit node", "the working pair goes on", third_overlap, True, ("sql",)),
    Point("24", True, SITES, "change and removal leave no moment without the DROPs", "the tunnel works again after the change", removal, True),
]


def chosen(part, only=None):
    points = [p for p in POINTS if part == "all" or p.part == part]
    if only:
        wanted = only.split(",")
        unknown = set(wanted) - {p.id for p in points}
        if unknown:
            raise SystemExit("no such point in this part: " + ", ".join(sorted(unknown)))
        points = [p for p in points if p.id in wanted]
    return points


def reach(lab, part):
    """The locations that a part of the drill works at."""
    return lab.sites[:1 if part == SAME else 3]


def run(lab, points):
    """Runs the points, always cleans up, and returns the exit code."""
    results = []
    try:
        for p in points:
            start = time.monotonic()
            lab.say(f"== {p.id} {p.what}")
            try:
                lab.hooked(*p.hooks)  # before the first change, which is the switch below
                if p.alone:
                    lab.alone(reach(lab, p.part))
                if p.id != "1":  # which switches it on at its end
                    for site in lab.sites[:1 if p.part == SAME else 2]:
                        if not lab.view(site)["enabled"]:
                            lab.switch(site)
                p.run(lab)
                results.append((p, ""))
            except Exception as e:  # also one that the drill did not foresee: it proves nothing, so the point failed
                kind = {Failed: "failed", Unrun: "could not run"}.get(type(e), type(e).__name__)
                results.append((p, f"{kind}: {e}"))
            lab.say(f"   {results[-1][1] or 'ok'} ({time.monotonic() - start:.0f} s)")
    finally:
        lab.say("== clean-up")
        left = lab.clean()
    lab.say("")
    for p, why in results:
        lab.say(f"{'ok  ' if not why else 'FAIL'} {'R' if p.release else ' '} {p.id:9} {p.what} [control: {p.control}]" + (f"\n         {why}" if why else ""))
    for what in left:
        lab.say("LEFT " + what)
    failed = [p for p, why in results if why]
    lab.say(f"{len(results) - len(failed)} of {len(results)} points passed, {sum(p.release for p in failed)} release gates failed")
    return 1 if failed or left or not results else 0


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--config", required=True)
    parser.add_argument("--part", choices=("same", "sites", "all"), default="all")
    parser.add_argument("--only", help="some points of the part, by their number, for example 4,8")
    parser.add_argument("--lab", action="store_true", help="run although a provider has peerings, a gateway or projects that the drill did not make; the points that need it alone then fail")
    args = parser.parse_args(argv)
    points = chosen(args.part, args.only)
    lab = Lab(load_config(args.config, args.part))
    try:
        foreign = lab.refuse_foreign(reach(lab, args.part))
    except Unrun as e:
        lab.say(str(e))
        return 2
    if foreign and not args.lab:
        lab.say("This does not look like a lab of its own: " + "; ".join(foreign) + f". Delete what an earlier run left: its projects start with {PREFIX}. Use --lab when others may be there")
        return 2
    return run(lab, points)


if __name__ == "__main__":
    sys.exit(main())
