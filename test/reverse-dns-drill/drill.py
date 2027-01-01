#!/usr/bin/env python3
"""Reverse DNS release drill. Run only against a dedicated, disposable lab."""

import argparse
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone
import ipaddress
import json
import os
from pathlib import Path
import select
import shlex
import signal
import subprocess
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid

ROOT = Path(__file__).resolve().parent
DNS = {"site": "192.0.2.53", "parent": "192.0.2.54", "resolver": "192.0.2.55", "other": "192.0.2.56"}
FORWARD = "example.org."
PARENT = "51.198.in-addr.arpa."
WHOLE = "100." + PARENT
CLASS_PARENT = "113.0.203.in-addr.arpa."
CLASS = "128/27." + CLASS_PARENT
NS = {key: f"ns-{key}.example.org." for key in DNS if key != "resolver"}
BLOCKS = ("198.51.100.0/24", "203.0.113.128/27")
ADMIN = "/admin/reverse-dns"
# Passes run once a minute and skip a row checked less than 30 s before, so the next
# look at a name can begin 90 s after a PUT. The rest is for the pass itself.
NEXT_PASS = 110


class Failure(Exception):
    pass


class Skip(Exception):
    pass


def need(ok, message):
    if not ok:
        raise Failure(message)


def wait_for(predicate, timeout=NEXT_PASS, every=2):
    end = time.monotonic() + timeout
    while True:
        result = predicate()
        if result:
            return result
        need(time.monotonic() < end, "condition did not converge")
        time.sleep(every)


def run(args, timeout=35):
    p = subprocess.run(args, capture_output=True, text=True, timeout=timeout, check=False)
    need(p.returncode == 0, "local command failed")
    return p.stdout.strip()


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None  # never send a credential to a redirected origin


def request(url, method, headers, body=None):
    req = urllib.request.Request(url, method=method, headers={"Content-Type": "application/json", **headers},
                                 data=None if body is None else json.dumps(body).encode())
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    try:
        response = opener.open(req, timeout=85)
    except urllib.error.HTTPError as err:
        response = err
    with response:
        raw = response.read()
        return response.status, response.headers, json.loads(raw) if raw and response.status < 300 else None


def reverse(ip):
    return ipaddress.ip_address(ip).reverse_pointer + "."


def target(ip):
    return ip.rsplit(".", 1)[1] + "." + CLASS


def rr(name, typ, *values):
    return {"name": name, "type": typ, "ttl": 5,
            "records": [{"content": value, "disabled": False} for value in values]}


class Fixture:
    def __init__(self):
        self.name = "xpt-" + uuid.uuid4().hex[:10]
        self.compose_cmd = ["docker", "compose", "-p", self.name, "-f", str(ROOT / "compose.yaml")]
        self.stopped = set()

    def compose(self, *args):
        return run(self.compose_cmd + list(args), timeout=90)

    def power(self, server, method, zone="", body=None):
        url = f"http://{DNS[server]}:8081/api/v1/servers/localhost/zones"
        if zone:
            url += "/" + urllib.parse.quote(zone, safe="").replace("%2F", "=2F")
        status, _, data = request(url, method, {"X-API-Key": "reverse-drill-fixture"}, body)
        need(200 <= status < 300, f"fixture PowerDNS HTTP {status}")
        return data

    def create(self, server, zone, *sets, soa_edit_api=None):
        body = {"name": zone, "kind": "Native", "nameservers": [NS[server]], "rrsets": sets}
        if soa_edit_api is not None:
            body["soa_edit_api"] = soa_edit_api
        self.power(server, "POST", body=body)

    def patch(self, server, zone, *sets):
        patches = [dict(s, changetype="REPLACE" if s["records"] else "DELETE") for s in sets]
        self.power(server, "PATCH", zone, {"rrsets": patches})

    def copy_secondary(self, zone, *overrides):
        # Mirror the full current snapshot, including deletions and the SOA serial.
        def key(record):
            return record["name"], record["type"]

        sets = {key(s): s for s in self.power("site", "GET", zone)["rrsets"]}
        sets.update((key(s), s) for s in overrides)
        for s in self.power("other", "GET", zone)["rrsets"]:
            if key(s) not in sets:
                sets[key(s)] = rr(s["name"], s["type"])
        self.patch("other", zone, *sets.values())

    def check_secondary_soa(self, zone):
        soa = self.dig("site", zone, "SOA", True)
        need(soa and self.dig("other", zone, "SOA", True) == soa, "secondary SOA differs from site SOA")

    def dig(self, server, owner, typ, direct=False):
        flags = ["+tcp", "+time=2", "+tries=1", "+noall", "+comments", "+answer"]
        if direct:
            flags.append("+norecurse")
        output = run(["dig", *flags, "@" + DNS[server], owner, typ])
        need("status: NOERROR," in output or "status: NXDOMAIN," in output, "DNS answer incomplete")
        if direct:
            need("aa" in output.partition("flags: ")[2].partition(";")[0].split(), "DNS answer not authoritative")
        return sorted(line.split(maxsplit=4)[-1].lower() for line in output.splitlines()
                      if line and not line.startswith(";") and line.split()[3] == typ
                      and (typ == "PTR" or line.split()[0].lower() == owner.lower()))

    def resolver_log(self):
        return self.compose("logs", "--no-color", "resolver")

    def a(self, name, ip):
        self.patch("parent", FORWARD, rr(name, "A", ip))

    def start(self):
        self.compose("up", "-d")
        for server in ("site", "parent", "other"):
            self.ready(server)
        self.create("parent", FORWARD, *(rr(name, "A", DNS[server]) for server, name in NS.items()))
        self.create("parent", PARENT, rr(WHOLE, "NS", NS["other"]))
        self.create("parent", CLASS_PARENT)
        self.create("other", WHOLE)
        self.create("other", "else.example.org.")

    def ready(self, server):
        def responds():
            try:
                if server == "resolver":
                    return self.dig(server, NS["site"], "A") == [DNS["site"]]
                self.power(server, "GET")
                return True
            except (Failure, OSError):
                return False
        wait_for(responds, 25)

    def toggle(self, server, up):
        if not up:
            self.stopped.add(server)
        hook = os.getenv(f"XPT_{server.upper()}_{'START' if up else 'STOP'}")
        if hook:
            run(shlex.split(hook), timeout=110)
        else:
            self.compose("start" if up else "stop", server)
        if up:
            self.stopped.discard(server)
            self.ready(server)

    def self_test(self, bad_ptr):
        ip, name = "198.51.100.7", "mail.example.org."
        self.a(name, ip)
        self.patch("other", WHOLE, rr(reverse(ip), "PTR", "wrong.example.org." if bad_ptr else name))
        need(self.dig("resolver", name, "A") == [ip], "recursive A mismatch")
        need(self.dig("other", reverse(ip), "PTR", True) == [name], "authoritative PTR mismatch")
        need(self.dig("resolver", reverse(ip), "PTR") == [name], "recursive PTR mismatch")
        wait_for(lambda: any(f"{reverse(ip)} PTR IN" in line for line in self.resolver_log().splitlines()), 5)
        ip = "203.0.113.129"
        self.create("site", CLASS)
        self.patch("site", CLASS, rr(target(ip), "PTR", name))
        self.patch("parent", CLASS_PARENT, rr(CLASS, "NS", NS["site"]), rr(reverse(ip), "CNAME", target(ip)))
        need(self.dig("resolver", reverse(ip), "PTR") == [name], "RFC 2317 traversal failed")
        self.create("other", CLASS, soa_edit_api="")
        self.copy_secondary(CLASS, rr(target(ip), "PTR", "stale.example.org."))
        self.check_secondary_soa(CLASS)
        need(self.dig("other", target(ip), "PTR", True) == ["stale.example.org."], "stale PTR control missing")
        moved = target("203.0.113.130")
        self.patch("site", CLASS, rr(target(ip), "PTR"), rr(moved, "PTR", name))
        self.copy_secondary(CLASS)
        self.check_secondary_soa(CLASS)
        need(self.dig("other", target(ip), "PTR", True) == [], "removed PTR survived secondary copy")
        need(self.dig("other", moved, "PTR", True) == [name], "secondary missed new PTR")


class Drill:
    def __init__(self, fixture, console):
        self.dns = fixture
        self.console = console
        self.api = os.environ["XPT_API"].rstrip("/")
        self.admin_token = os.environ["XPT_ADMIN_TOKEN"]
        self.token = os.environ["XPT_CUSTOMER_TOKEN"]
        self.service = os.environ["XPT_PVE"]
        self.networks = (os.environ["XPT_NETWORK"], os.environ["XPT_CLASSLESS_NETWORK"])
        self.psql = shlex.split(os.getenv("XPT_PSQL", ""))
        self.projects = []
        self.private_networks = {}
        self.switches = {}
        self.zones = {}
        self.zone_inputs = {}
        self.dns_id = self.org = None
        self.rollback = None
        self.legacy_reported = False

    def http(self, method, path, body=None, expect=(200,), *, token=None, base=None):
        status, _, doc = request((base or self.api) + path, method,
                                 {"Authorization": "Bearer " + (token or self.token)}, body)
        need(status in expect, f"unexpected HTTP {status} for {method}")
        return doc.get("data", doc) if isinstance(doc, dict) else doc

    def admin(self, method, path, body=None, expect=(200,)):
        return self.http(method, "/admin" + path, body, expect, token=self.admin_token)

    def path(self, pid, ip=None):
        base = f"/project/{pid}/public-addresses"
        return base if ip is None else f"{base}/{self.service}/{ip}/reverse"

    def addresses(self, pid, **kw):
        return self.http("GET", self.path(pid), **kw)

    def state(self, pid, ip):
        return next(a["reverse"] for a in self.addresses(pid) if a["ip"] == ip)

    def name(self, pid, ip, name, expect=(200,), **kw):
        return self.http("PUT", self.path(pid, ip), {"name": name.rstrip(".")}, expect, **kw)

    def clear(self, pid, ip, expect=(200,), **kw):
        return self.http("DELETE", self.path(pid, ip), expect=expect, **kw)

    def server(self, pid):
        row = self.http("POST", f"/project/{pid}/cloud", {"type": "SERVER", "data": {
            "name": self.dns.name + "-" + uuid.uuid4().hex[:5], "imageId": os.environ["XPT_IMAGE"],
            "flavorId": os.environ["XPT_FLAVOR"], "networkIds": [self.private_networks[pid]]}}, (200, 202))
        rid = row["id"]
        need(row["serviceId"] == self.service, "server placed on a different provider")

        def ready():
            current = self.http("GET", f"/project/{pid}/cloud/{rid}")
            status = current["data"]["server"]["status"]
            need(status != "ERROR", "server build failed")
            return status != "BUILD"
        wait_for(ready, 300)
        return rid

    def attach(self, pid, rid, index=0):
        result = self.http("POST", f"/project/{pid}/cloud/{rid}/action", {
            "action": "ATTACH_PUBLIC_NETWORK", "data": {"networkId": self.networks[index]}})
        ip = result["result"]["ip"]
        need(ipaddress.ip_address(ip) in ipaddress.ip_network(BLOCKS[index]), "IP outside fixture block")
        return ip

    def detach(self, pid, rid):
        self.http("POST", f"/project/{pid}/cloud/{rid}/action", {"action": "DETACH_PUBLIC_NETWORK"})

    def delete_server(self, pid, rid):
        self.http("DELETE", f"/project/{pid}/cloud/{rid}?type=SERVER", expect=(200, 202, 204))

    def networks_view(self):
        return {n["networkId"]: n for n in self.admin("GET", "/reverse-dns/networks")["networks"]
                if n["serviceId"] == self.service}

    def switch(self, index, on, provider):
        return self.admin("PUT", f"/reverse-dns/networks/{self.service}/{self.networks[index]}",
                          {"on": on, "dnsServiceId": provider})

    def setup(self):
        need(os.getenv("XPT_DISPOSABLE") == "1", "requires a disposable lab")
        for i, net in enumerate(self.networks):
            n = self.networks_view()[net]
            need(n["cidr"] == BLOCKS[i] and not n["on"] and not n["names"] and n["eligible"], "network is not a fresh fixture")
            self.switches[i] = n.get("dnsServiceId", "")
        need(not self.admin("GET", "/reverse-dns/zones"), "lab already has reverse zones")
        need(not self.admin("GET", "/reverse-dns/requests"), "lab already has provider requests")
        self.org = self.admin("POST", "/organizations", {"name": self.dns.name, "ownerSub": os.environ["XPT_OWNER"],
                                                         "billingProfileId": os.environ["XPT_BILLING_PROFILE"]})["id"]
        for letter in ("a", "b"):
            pid = self.admin("POST", "/project", {"projectName": f"{self.dns.name}-{letter}", "organizationId": self.org})["id"]
            self.projects.append(pid)
            self.admin("POST", f"/project/{pid}/external-service/{self.service}")
            net = self.http("POST", f"/project/{pid}/cloud", {
                "type": "NETWORK", "data": {"name": f"{self.dns.name}-{letter}"}}, (200, 202))
            self.private_networks[pid] = net["id"]
        self.a, self.b = self.projects
        self.vm = self.server(self.a)
        self.ip = self.attach(self.a, self.vm)
        self.mail = "mail.example.org."

    def disabled(self):
        self.setup()
        before = self.dns.resolver_log()
        need(self.state(self.a, self.ip)["offered"] is False, "address offered by default")
        self.name(self.a, self.ip, self.mail, (409,))
        self.clear(self.a, self.ip)
        time.sleep(65)  # cross one maintenance pass, not only the HTTP requests
        after = self.dns.resolver_log()
        need(after.startswith(before) and not any("IN" in line.split() for line in after[len(before):].splitlines()),
             "resolver saw a query while disabled")

    def enable(self):
        self.dns_id = self.admin("POST", "/service", {"name": self.dns.name, "secret": {"apiKey": "reverse-drill-fixture"},
            "config": {"provider": "powerdns", "apiUrl": f"http://{DNS['site']}:8081", "nameservers": [NS["site"]],
                       "ownershipResolvers": [DNS["resolver"] + ":53"], "region": "drill",
                       "regions": {"drill": {"displayName": "Drill"}}, "services": {"dns": {"drill": True}}}})["id"]
        if self.console:
            input("Admin console: switch on the /24 fixture, choosing the new Drill PowerDNS provider. Press Enter to check. ")
            need(self.networks_view()[self.networks[0]].get("dnsServiceId") == self.dns_id, "console picked a different resolver")
        else:
            self.switch(0, True, self.dns_id)
        self.switch(1, True, self.dns_id)
        need(self.state(self.a, self.ip)["offered"], "enabled network not offered")
        if self.console:
            input("Customer console: set mail.example.org on the drill server's public IP. Press Enter to check. ")
        else:
            self.name(self.a, self.ip, self.mail)
        self.waiting_forward()
        self.dns.a(self.mail, "198.51.100.250")
        time.sleep(NEXT_PASS)
        self.waiting_forward()
        self.dns.a(self.mail, self.ip)
        wait_for(lambda: self.state(self.a, self.ip)["state"] == "ASKED")

    def waiting_forward(self):
        v = self.state(self.a, self.ip)
        need(v["name"] == self.mail.rstrip(".") and v["state"] == "WAITING_FORWARD" and v["todo"], "wrong or missing A did not wait")

    def request_group(self, ip, action):
        return next((g for g in self.admin("GET", "/reverse-dns/requests")
                     if any(r["ip"] == ip and r["action"] == action for r in g["requests"])), None)

    def manual(self):
        g = self.request_group(self.ip, "SET")
        need(g and self.ip in g["text"] and self.mail.rstrip(".") in g["text"], "provider request text missing")
        self.dns.patch("other", WHOLE, rr(reverse(self.ip), "PTR", "wrong.example.org."))
        time.sleep(65)
        need(self.state(self.a, self.ip)["state"] != "ACTIVE", "wrong PTR became active")
        self.dns.patch("other", WHOLE, rr(reverse(self.ip), "PTR", self.mail))
        wait_for(lambda: self.state(self.a, self.ip)["state"] == "ACTIVE")
        need(not self.request_group(self.ip, "SET"), "completed request remained")
        self.delete_server(self.a, self.vm)
        self.vm_b = self.server(self.b)
        need(self.attach(self.b, self.vm_b) == self.ip, "manual PTR held address or allocator did not reuse lowest IP")
        wait_for(lambda: bool(self.state(self.b, self.ip).get("warning")))
        need(self.state(self.b, self.ip).get("current") == self.mail.rstrip("."), "wrong previous holder shown")
        wait_for(lambda: self.request_group(self.ip, "REMOVE"))
        self.dns.patch("other", WHOLE, rr(reverse(self.ip), "PTR"))
        wait_for(lambda: not self.state(self.b, self.ip).get("warning"))
        self.detach(self.b, self.vm_b)
        self.vm = self.server(self.a)
        need(self.attach(self.a, self.vm) == self.ip, "fixture did not reuse its first address")

    def prepare_zone(self, index, zone):
        spec = {"block": BLOCKS[index], "zone": zone, "dnsServiceId": self.dns_id,
                "serviceId": self.service, "networkId": self.networks[index]}
        preview = self.admin("POST", "/reverse-dns/zones/check", spec)
        need(not preview.get("incomplete") and preview.get("names") and preview.get("lines"), "inventory preview incomplete")
        self.zone_inputs[index] = spec
        if self.console and index == 0:
            input(f"Admin console: preview and create the /24 zone with provider {self.dns.name}. Press Enter to verify it. ")
            zones = self.admin("GET", "/reverse-dns/zones")
            view = next(v for v in zones if all(v.get(key) == value for key, value in spec.items()))
        else:
            view = self.admin("POST", "/reverse-dns/zones", spec)
        self.zones[index] = view["id"]
        need(view["state"] == "WAITING", "zone live before handoff")

    def check_zone(self, index):
        return self.admin("POST", f"/reverse-dns/zones/{self.zones[index]}/check")

    def zones_and_controls(self):
        d = self.dns
        ip = self.ip
        added, changed, removed = [reverse(f"198.51.100.{i}") for i in (251, 252, 253)]
        node, replacement = "node.example.org.", "changed.example.org."
        d.patch("other", WHOLE, rr(reverse(ip), "PTR", self.mail), rr(changed, "PTR", node, replacement), rr(removed, "PTR", node))
        self.prepare_zone(0, WHOLE)
        need(d.dig("site", changed, "PTR", True) == sorted([node, replacement]), "multiple PTR values lost during copy")
        d.patch("other", WHOLE, rr(added, "PTR", node), rr(changed, "PTR", replacement), rr(removed, "PTR"))
        d.patch("parent", PARENT, rr(WHOLE, "NS", NS["site"]), rr(WHOLE, "DS", "12345 13 2 " + "11" * 32))
        z = self.check_zone(0)
        need(z["state"] == "WAITING" and "DS record" in z.get("message", ""), "DS did not block unsigned zone")
        d.patch("parent", PARENT, rr(WHOLE, "DS"))
        if self.console:
            input("Admin console: run Check now after delegation and confirm the zone is live. Press Enter to verify it. ")
            zones = self.admin("GET", "/reverse-dns/zones")
            need(any(z["id"] == self.zones[0] and z["state"] == "LIVE" for z in zones), "console cutover not live")
        else:
            wait_for(lambda: self.check_zone(0)["state"] == "LIVE", 110)
        for owner, values in ((reverse(ip), [self.mail]), (added, [node]), (changed, [replacement]), (removed, [])):
            need(d.dig("site", owner, "PTR", True) == values, "late provider PTR change lost in cutover")

        self.vm_27 = self.server(self.a)
        self.ip_27 = self.attach(self.a, self.vm_27, 1)
        self.vm_b27 = self.server(self.b)
        self.b27 = self.attach(self.b, self.vm_b27, 1)
        node_ip = "203.0.113.158"
        d.patch("parent", CLASS_PARENT, rr(reverse(self.ip_27), "PTR", "class.example.org."), rr(reverse(node_ip), "PTR", node))
        self.prepare_zone(1, CLASS)
        d.patch("site", CLASS, rr(CLASS, "NS", NS["site"], NS["other"]))
        self.aliases = [str(i) for i in ipaddress.ip_network(BLOCKS[1])]
        d.create("other", CLASS, soa_edit_api="")
        d.copy_secondary(CLASS)
        d.patch("parent", CLASS_PARENT, rr(reverse(self.ip_27), "PTR"), rr(reverse(node_ip), "PTR"))
        d.patch("parent", CLASS_PARENT, rr(CLASS, "NS", NS["site"], NS["other"]),
                *(rr(reverse(i), "CNAME", target(i)) for i in self.aliases if i != self.b27))
        # An out-of-zone CNAME for one IP must not cause the portal to write there.
        d.patch("parent", FORWARD, rr("else.example.org.", "NS", NS["other"]))
        d.patch("parent", CLASS_PARENT, rr(reverse(self.b27), "CNAME", "foreign.else.example.org."))
        d.a("third.example.org.", self.b27)
        self.name(self.b, self.b27, "third.example.org.")
        wait_for(lambda: self.request_group(self.b27, "SET"))
        z = self.check_zone(1)
        need(z["state"] == "WAITING" and z["delegated"] == 31, "wrong RFC 2317 target allowed live")
        need(d.dig("other", "foreign.else.example.org.", "PTR", True) == [], "third-party PTR changed")
        self.clear(self.b, self.b27)
        wait_for(lambda: not d.dig("site", target(self.b27), "PTR", True))
        d.patch("parent", CLASS_PARENT, rr(reverse(self.b27), "CNAME", target(self.b27)))
        d.copy_secondary(CLASS, rr(target(node_ip), "PTR", "stale.example.org."))
        d.check_secondary_soa(CLASS)
        z = self.check_zone(1)
        need(z["state"] == "WAITING" and z["delegated"] == 32, "stale secondary allowed live")

        def live():
            # The cutover check itself may update the site zone.
            d.copy_secondary(CLASS)
            return self.check_zone(1)["state"] == "LIVE"

        wait_for(live, 100)
        for ns in ("site", "other"):
            need(d.dig(ns, target(self.ip_27), "PTR", True) == ["class.example.org."], "classless customer PTR mismatch")
            need(d.dig(ns, target(node_ip), "PTR", True) == [node], "classless node PTR mismatch")
        # Use one authoritative node again for subsequent cleanup writes.
        d.patch("site", CLASS, rr(CLASS, "NS", NS["site"]))
        d.patch("parent", CLASS_PARENT, rr(CLASS, "NS", NS["site"]))

    def publication(self):
        name = "write.example.org."
        self.dns.a(name, self.ip)
        self.dns.toggle("resolver", False)
        try:
            self.name(self.a, self.ip, name)
            need(self.state(self.a, self.ip)["state"] != "ACTIVE", "resolver outage allowed ACTIVE")
        finally:
            self.dns.toggle("resolver", True)
        self.name(self.a, self.ip, name)
        wait_for(lambda: self.state(self.a, self.ip)["state"] == "ACTIVE")
        need(self.dns.dig("site", reverse(self.ip), "PTR", True) == [name], "delegated PTR mismatch")
        need(self.dns.dig("resolver", name, "A") == [self.ip], "forward record mismatch")
        self.published = name

    def isolation(self):
        self.ip_b = self.attach(self.b, self.vm_b)
        tokens = []
        for level in ("read", "manage"):
            expires = datetime.now(timezone.utc) + timedelta(hours=1)
            data = self.http("POST", f"/project/{self.b}/access-tokens", {
                "name": self.dns.name + "-" + level, "level": level, "expiresAt": expires.isoformat()})
            tokens.append(data["token"])
        read, manage = tokens
        need(self.ip not in {a["ip"] for a in self.addresses(self.b, token=read)}, "foreign IP present in inventory")
        self.http("GET", self.path(self.a), expect=(404,), token=manage)
        self.name(self.b, self.ip, "other.example.org.", (404,), token=manage)
        self.clear(self.b, self.ip, (404,), token=manage)
        self.name(self.b, self.ip_b, "other.example.org.", (403,), token=read)
        self.clear(self.b, self.ip_b, (403,), token=read)
        self.name(self.b, self.ip_b, "other.example.org.", token=manage)
        self.clear(self.b, self.ip_b, token=manage)
        need(self.dns.dig("site", reverse(self.ip), "PTR", True) == [self.published], "foreign mutation changed the zone")
        self.detach(self.b, self.vm_b)

    def sql(self, query):
        return run(self.psql + ["-XqAt", "-v", "ON_ERROR_STOP=1", "-c", query])

    def held(self, ip=None, index=0):
        return self.sql('SELECT count(*) FROM "pvePublicIp" WHERE id = '
                        + sql_literal(f"{self.service}/{self.networks[index]}/{ip or self.ip}")
                        + " AND doc->>'nic' = 'dns-hold'") == "1"

    def legacy(self):
        rollout = os.getenv("XPT_ROLLOUT")
        previous, current = os.getenv("XPT_PREVIOUS_IMAGE"), os.getenv("XPT_CURRENT_IMAGE")
        if not self.psql or not rollout or not previous or not current:
            raise Skip("needs database probe and both release images with rollout command")
        # Keep the current, active classless PTR across the rollback, and exercise a held /24 allocation.
        need(self.held(), "hold missing before rollback")
        self.rollback = shlex.split(rollout) + [current]
        run(shlex.split(rollout) + [previous], timeout=300)
        status, headers, _ = request(self.api + f"/project/{self.b}", "GET", {"Authorization": "Bearer " + self.token})
        need(status == 200 and int(headers["X-Proxcloud-Api-Level"]) < 11, "previous API was not serving")
        need(self.held() and self.attach(self.b, self.vm_b) != self.ip, "old release reused held address")
        self.detach(self.b, self.vm_b)
        need(self.held(), "old release discarded hold")
        run(self.rollback, timeout=300)
        self.rollback = None
        need(self.state(self.a, self.ip_27)["name"] == "class.example.org" and self.held(), "upgrade lost name or hold")
        need(self.dns.dig("site", target(self.ip_27), "PTR", True) == ["class.example.org."], "rollback changed DNS")

    def hold(self, report):
        self.dns.toggle("site", False)
        try:
            self.delete_server(self.a, self.vm)
            need(self.attach(self.b, self.vm_b) != self.ip, "address was reused with PowerDNS down")
            self.detach(self.b, self.vm_b)
            self.legacy_reported = True
            report("10 previous release and back", self.legacy, optional=True)
        finally:
            if self.rollback:
                run(self.rollback, timeout=300)
                self.rollback = None
            self.dns.toggle("site", True)
        wait_for(lambda: not self.dns.dig("site", reverse(self.ip), "PTR", True), 130)
        if not self.psql:
            raise Skip("needs database probe to observe hold lift")
        need(self.held(), "address became available before the old TTL elapsed")
        wait_for(lambda: not self.held(), 430)
        need(self.attach(self.b, self.vm_b) == self.ip, "address not available after removal and TTL")

    def concurrency(self):
        api2 = os.getenv("XPT_API_2", "").rstrip("/")
        if not api2 or not self.psql:
            raise Skip("needs two replicas and a database probe")
        need(api2 != self.api, "second replica URL must be distinct")
        mail = "race.example.org."
        self.dns.a(mail, self.ip)
        key = sql_literal("dns-ptr:" + self.service + "/" + self.ip)
        with ThreadPoolExecutor(max_workers=2) as workers, subprocess.Popen(
                self.psql + ["-XqAt", "-v", "ON_ERROR_STOP=1"], text=True, stdin=subprocess.PIPE,
                stdout=subprocess.PIPE, stderr=subprocess.DEVNULL) as lock:
            try:
                lock.stdin.write(f"SELECT pg_backend_pid() FROM pg_advisory_lock(hashtext({key}));\n")
                lock.stdin.flush()
                need(select.select([lock.stdout], [], [], 10)[0], "lock session did not start")
                pid = int(lock.stdout.readline())
                counter = ("SELECT count(*) FROM pg_locks w JOIN pg_locks h USING (locktype,database,classid,objid,objsubid) "
                           f"WHERE h.pid={pid} AND h.granted AND NOT w.granted AND w.mode='ExclusiveLock'")
                put = workers.submit(self.name, self.b, self.ip, mail)
                wait_for(lambda: self.sql(counter) == "1" and not put.done(), 10, 0.2)
                delete = workers.submit(self.clear, self.b, self.ip, base=api2)
                wait_for(lambda: self.sql(counter) == "2" and not delete.done(), 10, 0.2)
            finally:
                lock.stdin.close()  # disconnect releases the lock even when the control failed
            put.result()
            delete.result()
        wait_for(lambda: not self.state(self.b, self.ip)["name"]
                 and not self.dns.dig("site", reverse(self.ip), "PTR", True), 130)

    def delete_project(self, pid):
        self.admin("DELETE", f"/project/{pid}/now", expect=(200, 404))
        wait_for(lambda: request(self.api + f"/admin/project/{pid}", "GET",
                                 {"Authorization": "Bearer " + self.admin_token})[0] == 404, 160)
        self.projects.remove(pid)

    def teardown(self):
        self.admin("POST", f"/project/{self.a}/DISABLED")
        self.name(self.a, self.ip_27, "suspended.example.org.", (409,))
        self.delete_project(self.a)
        wait_for(lambda: self.dns.dig("site", target(self.ip_27), "PTR", True) == [], 130)
        self.delete_project(self.b)
        self.admin("DELETE", f"/organizations/{self.org}")
        self.org = None
        if not self.psql:
            raise Skip("needs database probe to check project references")
        ids = ",".join(sql_literal(p) for p in (self.a, self.b))
        need(self.sql(f"SELECT count(*) FROM dns_ptr WHERE doc->>'projectId' IN ({ids})") == "0", "PTR rows still name a deleted project")
        wait_for(lambda: not self.held(self.ip_27, 1) and not self.held(), 430)

    def cleanup(self, report):
        if self.rollback:
            report("cleanup restore API image", lambda: run(self.rollback, timeout=300))
        for server in list(self.dns.stopped):
            report("cleanup restart " + server, lambda: self.dns.toggle(server, True))
        for pid in self.projects[:]:
            report("cleanup delete drill project", lambda: self.delete_project(pid))
        if self.org:
            report("cleanup delete drill organization", lambda: self.admin("DELETE", f"/organizations/{self.org}"))
        if self.zone_inputs.keys() - self.zones.keys():
            def find_partial_zones():
                for z in self.admin("GET", "/reverse-dns/zones"):
                    for i, spec in self.zone_inputs.items():
                        if all(z.get(key) == value for key, value in spec.items()):
                            self.zones[i] = z["id"]
            report("cleanup discover partially created drill zones", find_partial_zones)
        for index in list(self.zones):
            def remove_zone():
                d = self.dns
                if index == 0:
                    # Return the node PTRs before moving delegation. Only these
                    # fixture owners were used for non-customer records.
                    for i in (251, 252, 253):
                        owner = reverse(f"198.51.100.{i}")
                        records = set(d.dig("other", owner, "PTR", True)) | set(d.dig("site", owner, "PTR", True))
                        d.patch("other", WHOLE, rr(owner, "PTR", *sorted(records)))
                    d.patch("other", WHOLE, rr(reverse(self.ip), "PTR"))
                    d.patch("parent", PARENT, rr(WHOLE, "DS"), rr(WHOLE, "NS", NS["other"]))
                else:
                    d.patch("parent", CLASS_PARENT, rr(CLASS, "NS"), *(rr(reverse(str(i)), "CNAME")
                            for i in ipaddress.ip_network(BLOCKS[1])))
                    node_ip = "203.0.113.158"
                    ptr = d.dig("site", target(node_ip), "PTR", True)
                    d.patch("parent", CLASS_PARENT, rr(reverse(node_ip), "PTR", *ptr))
                wait_for(lambda: self.check_zone(index)["state"] == "WAITING", 100)
                self.admin("DELETE", f"/reverse-dns/zones/{self.zones[index]}")
            report("cleanup remove delegation and drill zone", remove_zone)
        if self.dns_id:
            for i, old in self.switches.items():
                def restore_switch():
                    if self.networks_view()[self.networks[i]].get("dnsServiceId") == self.dns_id:
                        self.switch(i, False, old)
                report("cleanup restore network switch", restore_switch)
            report("cleanup remove drill provider", lambda: self.admin("DELETE", f"/service/{self.dns_id}", expect=(200, 204)))


def sql_literal(value):
    return "'" + value.replace("'", "''") + "'"


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--dns-only", action="store_true", help="check isolated DNS fixtures, without ProxCloud")
    p.add_argument("--bad-ptr", action="store_true", help="DNS-only negative control: insert a wrong PTR")
    p.add_argument("--console", action="store_true", help="pause for live console steps, then verify through API")
    args = p.parse_args()
    if args.bad_ptr and not args.dns_only:
        p.error("--bad-ptr requires --dns-only")
    failed = False

    def report(label, step, optional=False):
        nonlocal failed
        try:
            step()
        except Skip as err:
            failed = True
            print(f"SKIP {label}: {err}", flush=True)
            return optional
        except Exception as err:
            failed = True
            # Do not print responses, command output, URL, headers, or external exception text.
            print(f"FAIL {label}: {err if isinstance(err, Failure) else type(err).__name__}", flush=True)
            return optional
        print(f"PASS {label}", flush=True)
        return True

    dns = Fixture()
    drill = None
    try:
        if not report("start isolated DNS fixtures", dns.start):
            return 1
        if args.dns_only:
            report("DNS fixture A, PTR and RFC 2317", lambda: dns.self_test(args.bad_ptr))
        else:
            drill = Drill(dns, args.console)
            ready = True
            for label, step in (
                ("01 off by default; resolver silent", drill.disabled),
                ("02 switch on; wait for correct A", drill.enable),
                ("03 manual requests and previous holder warning", drill.manual),
                ("04 /24 and RFC 2317 inventory, DS, third authority, stale NS", drill.zones_and_controls),
                ("05 publication and resolver outage", drill.publication),
                ("06 foreign address and project token isolation", drill.isolation),
                ("07 release and TTL hold", lambda: drill.hold(report)),
                ("08 ordered same-address PUT and DELETE", drill.concurrency),
                ("09 suspension, project deletion and organization deletion", drill.teardown),
                ("11 live consoles", lambda: None if args.console else no_console()),
            ):
                if ready:
                    ready = report(label, step, optional=label.startswith(("07", "08")))
                else:
                    print(f"SKIP {label}: preceding point did not pass", flush=True)
            if not drill.legacy_reported:
                print("SKIP 10 previous release and back: hold was not reached", flush=True)
    except (KeyboardInterrupt, Exception) as err:
        failed = True
        print("FAIL drill: " + type(err).__name__, flush=True)
    finally:
        try:
            if drill:
                report("cleanup lab API", lambda: drill.cleanup(report))
        finally:
            report("cleanup isolated DNS fixtures", lambda: dns.compose("down", "--volumes"))
    return int(failed)


def no_console():
    raise Skip("run with --console and use both live consoles")


if __name__ == "__main__":
    def interrupted(*_):
        raise KeyboardInterrupt

    signal.signal(signal.SIGTERM, interrupted)
    raise SystemExit(main())
