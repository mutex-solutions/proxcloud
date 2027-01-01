#!/usr/bin/env python3
"""Traffic drill of host and path rules on one disposable load balancer, through two API replicas.

  python3 test/e2e/lb_http.py PHASE...      phases: access routes sessions health offer delivery suspension

Fixtures, environment and expected results are in lb_http.md. Every phase starts from an empty configuration and puts
it back. The drill edits only the load balancer it is given: it creates and deletes nothing. It stops at the first
control that fails, names it and exits with 1. "DO" lines ask the operator for one action and wait for its effect. Only
suspension reads an answer from the terminal.
"""
import contextlib
import hashlib
import http.client
import http.cookies
import json
import os
import re
import secrets
import select
import signal
import ssl
import stat
import sys
import time
import types
import urllib.parse

ORIGINS = ("web-a", "web-b", "api")
FIXED = {403: "Forbidden", 503: "Maintenance"}
EMPTY = {"listeners": [], "pools": []}
COOKIE = "PCLB_web"
# What only the platform writes, and the defaults it fills in: neither is a difference between two configurations.
PLATFORM = {"certFiles", "vip", "address", "stamp", "missing", "node"}
DEFAULTS = {"weight": 1, "algorithm": "roundrobin"}


class Stop(Exception):
    """A control that failed. Its text is printed, so it never holds an answer, a header or a credential."""


class Unreachable(Exception):
    """No answer, or a 5xx: whether a write was saved is unknown."""


SILENT = (Unreachable, OSError, http.client.HTTPException)  # says nothing about the control: neither good nor bad


def plain(value):
    """A configuration without platform fields, defaults and empty values."""
    if isinstance(value, dict):
        out = {k: plain(v) for k, v in value.items() if k not in PLATFORM and DEFAULTS.get(k) != v}
        return {k: v for k, v in out.items() if v not in (None, "", 0, [], {})}
    return [plain(v) for v in value] if isinstance(value, list) else value


def lists(lb):
    return {"listeners": lb.get("listeners"), "pools": lb.get("pools")}


def request(conn, method, target, headers, body=None):
    """One request on its own connection, with exactly these headers. Redirects are answers, never followed."""
    try:
        conn.putrequest(method, target, skip_host=True, skip_accept_encoding=True)
        for key, value in headers.items():
            conn.putheader(key, value)
        conn.endheaders(body)
        res = conn.getresponse()
        return res.status, res.headers, res.read(4 << 20)
    finally:
        conn.close()


class API:
    def __init__(self, base, ca):
        url = urllib.parse.urlsplit(base)
        if url.username or url.query or not url.hostname or \
                url.scheme != "https" and (url.scheme, url.hostname) not in (("http", "127.0.0.1"), ("http", "localhost")):
            raise SystemExit("E2E_LB_API_A and E2E_LB_API_B need https://, or http:// on this machine's loopback")
        self.url, self.context = url, ssl.create_default_context(cafile=ca) if url.scheme == "https" else None

    def call(self, token, method, path, body=None):
        """(status, API level, data) of one request."""
        raw = json.dumps(body).encode() if body is not None else b""
        headers = {"Host": self.url.netloc, "Content-Type": "application/json", "Content-Length": str(len(raw)), "Connection": "close"}
        if token:
            headers["Authorization"] = "Bearer " + token
        try:
            if self.context:
                conn = http.client.HTTPSConnection(self.url.hostname, self.url.port or 443, timeout=10, context=self.context)
            else:
                conn = http.client.HTTPConnection(self.url.hostname, self.url.port or 80, timeout=10)
            conn.connect()
            conn.sock.settimeout(300)
            status, got, raw = request(conn, method, self.url.path.rstrip("/") + path, headers, raw)
        except (OSError, http.client.HTTPException):
            raise Unreachable from None
        if status >= 500:
            raise Unreachable
        try:
            doc = json.loads(raw)
        except ValueError:
            doc = None
        level = got.get("X-Proxcloud-Api-Level", "")
        return status, int(level) if level.isdigit() else 0, doc.get("data") if isinstance(doc, dict) else None


class Traffic:
    """Requests to the load balancer's address. It never sees an API credential."""

    def __init__(self, vip, ca):
        self.vip = vip
        self.named = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
        self.named.load_verify_locations(ca)
        # For no SNI or an unknown one: the chain is still verified, and expect() compares the exact certificate.
        self.default = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
        self.default.check_hostname = False
        self.default.load_verify_locations(ca)

    def send(self, port, host, target, sni=None, cookie=None, verify_name=True, tls=None):
        """(status, headers, body, SHA-256 of the certificate or None) on a new connection."""
        tls = port == 443 if tls is None else tls
        conn = http.client.HTTPConnection(self.vip, port, timeout=10)
        conn.connect()
        leaf = None
        headers = {"Host": host, "X-Forwarded-Proto": "spoofed", "Connection": "close"}
        if cookie:
            headers["Cookie"] = f"{COOKIE}={cookie}"
        try:
            if tls:
                conn.sock = (self.named if sni and verify_name else self.default).wrap_socket(conn.sock, server_hostname=sni)
                leaf = hashlib.sha256(conn.sock.getpeercert(True)).hexdigest()
        except BaseException:
            conn.close()
            raise
        return (*request(conn, "GET", target, headers), leaf)


def classify(answer, target, port):
    """What answered, in words that are safe to print."""
    status, headers, body, _ = answer
    text = body.decode("latin-1")
    origin = re.fullmatch(r"drill (\S+) (\S+) (\S+)\n?", text)
    if origin and origin[1] in ORIGINS:
        if status != 200:
            return f"{origin[1]} with status {status}"
        if origin[2] != target:
            return f"{origin[1]} with another path or query"
        return origin[1] if port != 443 or origin[3] == "https" else f"{origin[1]} with a wrong X-Forwarded-Proto"
    if status in FIXED and text.strip() == FIXED[status] and headers.get("Content-Type", "").startswith("text/plain"):
        return f"fixed {status}"
    if status == 503 and "drill" not in text and FIXED[503] not in text:
        return "no server"
    return f"status {status}"


def typed():
    """What the operator has typed since the last call, None when nothing."""
    return os.read(0, 1 << 16).decode("utf-8", "replace") or None if select.select([0], [], [], 0)[0] else None


class Drill:
    def __init__(self, cfg, a, b, traffic, sleep=time.sleep, clock=time.monotonic, out=print, typed=typed):
        self.cfg, self.a, self.b, self.traffic = cfg, a, b, traffic
        self.sleep, self.clock, self.out, self.typed = sleep, clock, out, typed
        # A pool of every configuration of this run has this name. So equal lists are this run's own, also after a save
        # without an answer: nobody else writes the name.
        self.mark = "drill-" + secrets.token_hex(4)
        self.mine = [plain(EMPTY)]  # the configurations this run can have left there
        self.seen = [plain(EMPTY)]  # those a replica may still read while the next one is loaded
        self.lost = None  # a save without an answer that could still be accepted after the cleanup
        self.leaf = []  # SHA-256 of the shop and the assets certificate, as the API lists them

    # Output and waiting

    def ok(self, name):
        self.out("ok   " + name)

    def check(self, name, good, why="not as expected"):
        if not good:
            raise Stop(f"{name}: {why}")
        self.ok(name)

    def operator(self, text):
        self.out(f"DO   {text} (within {self.cfg.wait} s)")

    def until(self, name, done, why="did not happen in time"):
        end = self.clock() + self.cfg.wait
        while True:
            try:
                if done():
                    return self.ok(name)
            except SILENT:
                pass
            if self.clock() >= end:
                raise Stop(f"{name}: {why}")
            self.sleep(self.cfg.poll)

    # API

    def get(self, api, path, token=None):
        status, _, data = api.call(token or self.cfg.token, "GET", path)
        return data if status == 200 else None

    def act(self, api, verb, data=None, token=None, project=None):
        path = f"/project/{project or self.cfg.project}/cloud/{self.cfg.lb}/action"
        status, _, got = api.call(self.cfg.token if token is None else token, "POST", path, {"action": verb, "data": data or {}})
        return status, got

    def row(self, api, vip=True):
        """The load balancer as api reads it. Anything but the tenant's own balancer stops the run."""
        row = self.get(api, f"/project/{self.cfg.project}/cloud/{self.cfg.lb}")
        if not isinstance(row, dict) or (row.get("id"), row.get("projectId"), row.get("type")) != (self.cfg.lb, self.cfg.project, "LOAD_BALANCER"):
            raise Stop("load balancer: the project has no such load balancer")
        lb = (row.get("data") or {}).get("loadbalancer")
        if not isinstance(lb, dict) or "listeners" not in lb or "pools" not in lb:
            raise Stop("load balancer: its configuration is unknown")
        if lb.get("cluster") is not None:
            raise Stop("load balancer: it belongs to a Kubernetes cluster")
        if vip and lb.get("publicIp") != self.cfg.vip:
            raise Stop("address: the load balancer has another public address")
        return row, lb

    def offer(self, api, token=None):
        """lbHttpRouting of the one location this load balancer runs on, "" when the answer leaves it out."""
        found = [at for at in self.get(api, f"/project/{self.cfg.project}/resource-types", token) or [] if at.get("serviceId") == self.service]
        return found[0].get("lbHttpRouting", "") if len(found) == 1 and found[0].get("provider") == "proxmox" else None

    def certificates(self, api):
        certs = {c.get("id"): c for c in self.get(api, f"/project/{self.cfg.project}/certificates") or []}
        return [certs.get(i) or {} for i in (self.cfg.shop_cert, self.cfg.assets_cert)]

    def health(self):
        status, got = self.act(self.a, "GET_HEALTH")
        return got if status == 200 and isinstance(got, dict) else {}

    def answering(self):
        """How many appliances answer the platform through their guest agents, None when that cannot be read."""
        apps = self.health().get("appliances")
        return sum(bool(a.get("role")) for a in apps) if apps else None

    def holder(self):
        up = [a.get("serverId") for a in self.health().get("appliances") or [] if a.get("holdsVip")]
        return up[0] if len(up) == 1 else None

    def member(self, pool, status):
        """Every address of pool reads status (the list names one pool member or a whole pool)."""
        name, _, server = pool.partition("/")
        got = [m.get("status", "") for m in self.health().get("result") or [] if m.get("pool") == name and server in ("", m.get("serverId"))]
        return bool(got) and all(s.startswith(status) for s in got)

    # Writes: always against a baseline just read, and only over a configuration of this run

    def baseline(self, api, vip=True):
        lb = self.row(api, vip)[1]
        if plain(lists(lb)) not in (*self.mine, self.lost):
            raise Stop("competing edit: somebody else changed this load balancer; it is left as it is")
        return lists(lb)

    def write(self, spec, api=None, base=None, guarded=True, vip=True):
        """The status of one save, 0 when the answer was lost. It is never repeated here."""
        now = self.baseline(self.a, vip)
        data = {"expected": base or now, **spec} if guarded else dict(spec)
        want = plain(spec)
        self.mine = [plain(now), want]
        # A save that is still on its way is refused once the configuration is not the one it expects. That does not
        # stop one that expects an empty configuration, or none: after the cleanup it would be accepted.
        if want and not plain(data.get("expected")):
            self.lost = want
        try:
            status, _ = self.act(api or self.a, "UPDATE_CONFIG", data)
        except Unreachable:
            return 0
        if want and status in (200, 400, 401, 403, 404, 409):
            self.lost = None  # the API has answered it: it does not arrive later
        if status == 200:
            self.mine = [want]
        elif status in (400, 401, 403, 409):  # refused before the save
            self.mine = [plain(now)]
        return status  # any other, as a 404: the API answers it too when it cannot read the row again after the save

    def converge(self, name, spec):
        want = plain(spec)

        def current():
            for api in (self.a, self.b):
                lb = self.row(api)[1]
                have = plain(lists(lb))
                if have != want and have not in self.seen:
                    raise Stop(f"{name}: competing edit: somebody else changed this load balancer")
                if have != want or lb.get("converged") is not True:
                    return False
            return True
        self.until(name, current, "a replica still reads another configuration, or an appliance has not loaded this one")
        self.seen = [want]

    def save(self, name, spec, api=None):
        self.seen = list(self.mine)
        status = self.write(spec, api)
        if status not in (200, 400, 401, 403, 409) and plain(self.baseline(self.a)) == plain(spec):
            self.mine, self.lost = [plain(spec)], None  # saved, only the answer did not say so
        elif status != 200:
            raise Stop(f"{name}: the save was refused or lost (status {status})")

    def apply(self, name, spec):
        self.save(name, spec)
        self.converge(name, spec)

    def waiting(self, spec, *apis):
        """The replicas read spec as saved and not loaded."""
        rows = [self.row(api)[1] for api in apis]
        return all(plain(lists(lb)) == plain(spec) and lb.get("converged") is not True for lb in rows)

    @contextlib.contextmanager
    def held(self):
        """What is saved inside is not loaded: no appliance can be reached."""
        self.operator("Stop the guest agent on both appliances (systemctl stop qemu-guest-agent)")
        try:
            self.until("no appliance can take a change", lambda: self.answering() == 0)
            yield
        finally:
            self.operator("Start the guest agent on both appliances again. If the project is suspended, first resume the two VMs in Proxmox")

    def refused(self, name, spec, status, traffic=(), **how):
        """The save answers status, and neither the configuration on both replicas nor the traffic changes."""
        before = plain(self.baseline(self.a))
        got = self.write(spec, **how)
        if got != status:
            raise Stop(f"{name}: status {got}, expected {status}")
        for api in (self.a, self.b):
            if plain(lists(self.row(api)[1])) != before:
                raise Stop(f"{name}: the refused save changed the configuration")
        for probe in traffic:
            self.expect(f"{name}, then {probe[0]}", *probe[1:])
        self.ok(name)

    # Traffic

    def probe(self, port, host, target, sni=None, cookie=None):
        """(what answered, the answer), the certificate checked against the one the API lists."""
        known = {self.cfg.shop: 0, self.cfg.assets: 1}
        answer = self.traffic.send(port, host, target, sni=sni, cookie=cookie, verify_name=sni in known)
        if port == 443 and answer[3] != self.leaf[known.get(sni, 0)]:
            return "the wrong certificate", answer
        return classify(answer, target, port), answer

    def expect(self, name, port, host, target, want, sni="host", cookie=None):
        sni = host.split(":")[0].lower() if sni == "host" and port == 443 else None if sni == "host" else sni
        try:
            got, answer = self.probe(port, host, target, sni, cookie)
        except (OSError, http.client.HTTPException) as e:
            raise Stop(f"{name}: no verified answer ({type(e).__name__})") from None
        if want.startswith("308 "):
            places = answer[1].get_all("Location") or []
            self.check(name, answer[0] == 308 and places == [want[4:]], "no 308, or another Location")
        else:
            self.check(name, got in want.split("|"), f"{got}, expected {want}")
        return got, answer

    def sticky(self, name, cookie, want):
        for _ in range(8):
            got = self.probe(443, self.cfg.shop, "/", self.cfg.shop, cookie)[0]
            if got != want:
                raise Stop(f"{name}: {got}, expected {want}")
        self.ok(name)

    def both(self, name):
        """New clients without a cookie reach both servers."""
        got = {self.expect(name, 443, self.cfg.shop, "/", "web-a|web-b")[0] for _ in range(12)}
        self.check(name + " on both servers", got == {"web-a", "web-b"}, "only one server answered")

    def session(self):
        """(cookie, origin) of a new client. The cookie's value is never printed."""
        got, answer = self.expect("a new client gets a server", 443, self.cfg.shop, "/", "web-a|web-b")
        jar = http.cookies.SimpleCookie()
        for line in answer[1].get_all("Set-Cookie") or []:
            jar.load(line)
        morsel = jar.get(COOKIE)
        self.check("the session cookie is Secure and HttpOnly", morsel and morsel.value and morsel["secure"] and morsel["httponly"])
        return morsel.value, got

    def routes(self, fixed="fixed 503", assets="api"):
        shop, other, c = self.cfg.shop, self.cfg.assets, "unlisted.example.org"
        return [
            ("the shop with path and query", 443, shop, "/cart/1?x=1&y=%2F", "web-a|web-b"),
            ("a Host in mixed case with a port", 443, shop.title() + ":443", "/", "web-a|web-b"),
            ("the prefix itself", 443, shop, "/api", "api"),
            ("a path below the prefix", 443, shop, "/api/1?q=2", "api"),
            ("/apix is not below /api", 443, shop, "/apix", "web-a|web-b"),
            ("an encoded slash is not decoded", 443, shop, "/api%2F1", "web-a|web-b"),
            ("paths are case sensitive", 443, shop, "/API", "web-a|web-b"),
            ("the exact path before the broader prefix", 443, shop, "/api/import", fixed),
            ("the exact path ignores the query", 443, shop, "/api/import?x=1", fixed),
            ("below the exact path the prefix matches", 443, shop, "/api/import/x", "api"),
            ("the second host with its own certificate", 443, other, "/", assets),
            ("rules read Host, not SNI", 443, other, "/", assets, shop),
            ("an unlisted Host gets the empty default", 443, c, "/", "no server", shop),
            ("no SNI gets the first certificate", 443, shop, "/", "web-a|web-b", None),
            ("an unknown SNI gets the first certificate", 443, shop, "/", "web-a|web-b", c),
            ("HTTP redirects to the configured host", 80, shop.title() + ":80", "/cart?x=1&y=%2F", f"308 https://{shop}/cart?x=1&y=%2F"),
            ("an unlisted Host on HTTP gets the empty default", 80, c, "/", "no server"),
        ]

    def check_routes(self, **how):
        for probe in self.routes(**how):
            self.expect(*probe)

    def policy(self, status=503, reverse=False):
        cfg = self.cfg

        def members(*servers):
            return [{"serverId": s.partition(":")[0], "port": int(s.partition(":")[2])} for s in servers]
        ready = {"type": "http", "path": "/ready"}
        web = members(cfg.web_a, cfg.web_b)
        return {
            "listeners": [
                {"port": 80, "protocol": "http", "pool": self.mark, "rules": [{"host": cfg.shop, "action": "redirect_https"}]},
                {"port": 443, "protocol": "https", "pool": self.mark, "certificates": [cfg.shop_cert, cfg.assets_cert], "rules": [
                    {"host": cfg.shop, "path": "/api/import", "action": "fixed", "status": status},
                    {"host": cfg.shop, "pathPrefix": "/api", "action": "forward", "pool": "api"},
                    {"host": cfg.assets, "action": "forward", "pool": "api"},
                    {"host": cfg.shop, "action": "forward", "pool": "web"}]}],
            "pools": [
                {"name": self.mark, "protocol": "http", "members": []},
                {"name": "api", "protocol": "http", "members": members(cfg.api), "healthCheck": ready},
                {"name": "web", "protocol": "http", "members": web[::-1] if reverse else web, "healthCheck": ready,
                 "sessionPersistence": {"type": "cookie", "timeout": 1800}}]}

    def with_rules(self, pick):
        """The policy with the HTTPS rules that pick makes of the four."""
        spec = self.policy()
        spec["listeners"][1]["rules"] = pick(spec["listeners"][1]["rules"])
        return spec

    # Phases

    def start(self):
        for name, api in (("API A", self.a), ("API B", self.b)):
            try:
                _, level, project = api.call(self.cfg.token, "GET", f"/project/{self.cfg.project}")
                self.check(name + " has the API level", level >= self.cfg.level, f"level {level}, expected {self.cfg.level}")
                self.check(name + " reads an active project", isinstance(project, dict) and project.get("status") == "ENABLED")
                row, lb = self.row(api)
                self.service = row.get("serviceId")
                self.check(name + " reads an active pair", lb.get("ha") is True and lb.get("status") == "ACTIVE")
                self.check(name + " reads an empty configuration", plain(lists(lb)) == plain(EMPTY), "the load balancer is in use")
                self.check(name + " offers HTTP routing on this provider", self.offer(api) == "edit")
                certs = self.certificates(api)
            except Unreachable:
                raise Stop(f"{name}: no answer") from None
            names = [c.get("dnsNames") or [] for c in certs]
            self.leaf = [(c.get("fingerprint") or "").lower() for c in certs]
            self.check(name + " lists two certificates with separate names", all(self.leaf) and self.leaf[0] != self.leaf[1] and
                       self.cfg.shop in names[0] and self.cfg.assets in names[1] and
                       self.cfg.assets not in names[0] and self.cfg.shop not in names[1])
        self.mine, self.seen = [plain(EMPTY)], [plain(EMPTY)]

    def restore(self):
        """Back to the empty configuration, unless somebody else has changed it since."""
        def empty():
            have = plain(self.baseline(self.a, vip=False))
            if have == self.lost:
                self.lost = None  # it has arrived, and does so once
            return have == plain(EMPTY) or self.write(EMPTY, vip=False) == 200  # else: read again, and compare again
        self.until("cleanup: the configuration is empty again", empty, "it still holds the drill's rules")
        if self.lost:
            self.until("cleanup: the save without an answer has arrived and is removed", lambda: empty() and self.lost is None,
                       "uncertain: a save without an answer can still bring rules back. Read the load balancer again later")
        self.seen = [plain(EMPTY)]
        self.converge("cleanup: both replicas and appliances are current", EMPTY)

    def access(self):
        cfg, same = self.cfg, {"expected": self.baseline(self.a), **EMPTY}  # changes nothing, even when wrongly accepted
        row = f"/cloud/{cfg.lb}"
        for name, api in (("API A", self.a), ("API B", self.b)):
            def status(token, path):
                return api.call(token, "GET", path)[0]
            self.check(name + ": the other project's token works there", status(cfg.foreign, f"/project/{cfg.foreign_project}") == 200)
            self.check(name + ": no credential", status("", f"/project/{cfg.project}{row}") == 401)
            self.check(name + ": the other project does not find the row", status(cfg.foreign, f"/project/{cfg.foreign_project}{row}") == 404)
            self.check(name + ": the other project's token does not read this one", status(cfg.foreign, f"/project/{cfg.project}{row}") in (403, 404))
            self.check(name + ": the read-only token reads the row", status(cfg.reader, f"/project/{cfg.project}{row}") == 200)
            self.check(name + ": the read-only token is offered no rules", self.offer(api, cfg.reader) == "")
            for verb, data in (("GET_HEALTH", {}), ("UPDATE_CONFIG", same)):
                self.check(f"{name}: {verb} on the row through the other project", self.act(api, verb, data, cfg.foreign, cfg.foreign_project)[0] == 404)
                self.check(f"{name}: {verb} with the other project's token", self.act(api, verb, data, cfg.foreign)[0] in (403, 404))
                self.check(f"{name}: {verb} with the read-only token", self.act(api, verb, data, cfg.reader)[0] == 403)

    def phase_routes(self):
        plan = self.policy()
        web = {**plan["pools"][2], "name": self.mark}
        del web["sessionPersistence"]
        self.apply("control without rules", {"listeners": [{"port": 80, "protocol": "http", "pool": self.mark}], "pools": [web]})
        answer = self.expect("any Host reaches the pool without rules", 80, "unlisted.example.org", "/api/import", "web-a|web-b")[1]
        self.check("no session cookie without rules", not answer[1].get_all("Set-Cookie"))
        old = self.baseline(self.a)
        self.refused("rules need the configuration that was read", plan, 409, guarded=False)
        self.apply("the rules are saved and loaded", plan)
        self.check_routes()
        some = [self.routes()[i] for i in (0, 3, 7, 10)]
        self.refused("a stale baseline on the second replica", EMPTY, 409, some, api=self.b, base=old)
        for name, change in (("a path with an empty segment", {"pathPrefix": "/api//x"}), ("an unknown field", {"header": "x"}),
                             ("a forward with a status", {"status": 200}), ("a Host in upper case", {"host": self.cfg.shop.upper()})):
            self.refused(name, self.with_rules(lambda r, c=change: [r[0], {**r[1], **c}, *r[2:]]), 400)
        self.refused("a baseline without pools", plan, 400, some, base={"listeners": []})

    def sessions(self):
        self.apply("the rules are saved and loaded", self.policy())
        self.both("new clients")
        cookie, server = self.session()
        self.sticky("a client with the cookie stays on its server", cookie, server)
        self.both("new clients beside it")
        self.apply("the servers in another order", self.policy(reverse=True))
        self.sticky("the cookie still names its server", cookie, server)
        before = self.holder()
        self.check("one appliance holds the address", before)
        self.operator("Stop keepalived on the appliance that holds the address")
        self.until("the other appliance holds the address", lambda: self.holder() not in (None, before))
        self.until("the address answers again", lambda: self.probe(443, self.cfg.shop, "/", self.cfg.shop, cookie)[0] == server)
        self.sticky("the cookie names the same server on the other appliance", cookie, server)
        self.operator("Start keepalived there again")
        self.converge("the pair is current at the same address", self.policy(reverse=True))

    def phase_health(self):
        shop, plan = self.cfg.shop, self.policy()
        self.apply("the rules are saved and loaded", plan)
        cookie, server = self.session()
        other = "web-b" if server == "web-a" else "web-a"
        vm = (self.cfg.web_a if server == "web-a" else self.cfg.web_b).partition(":")[0]
        self.operator(f"Make /ready answer 503 on {server}")
        self.until(f"{server} is down", lambda: self.member("web/" + vm, "DOWN"))
        self.sticky("its client moves to the other server", cookie, other)
        self.operator("Make /ready answer 503 on api too")
        self.until("the pool that only a rule names is down", lambda: self.member("api", "DOWN"))
        self.expect("its rule answers 503, not the next rule's pool", 443, shop, "/api/1", "no server")
        self.expect("the other rule still serves", 443, shop, "/", other)
        self.operator(f"Make /ready answer 200 on {server} and api")
        self.until("every server is up", lambda: self.member("web", "UP") and self.member("api", "UP"))
        self.expect("the rule serves again", 443, shop, "/api/1", "api")
        self.both("new clients after the recovery")

    def phase_offer(self):
        self.apply("the rules are saved and loaded", self.policy())
        some = [self.routes()[i] for i in (0, 3, 7, 10)]
        self.operator("Close the offer: HTTP routing and cookie sessions, on the provider's New resources tab")
        self.until("both replicas offer removal only", lambda: self.offer(self.a) == self.offer(self.b) == "clear")
        self.check_routes()
        extra = {"host": self.cfg.shop, "path": "/new", "action": "fixed", "status": 200}
        self.refused("a closed offer takes no new rule", self.with_rules(lambda r: [extra, *r]), 409, some)
        self.refused("a closed offer takes no other order", self.with_rules(lambda r: [r[1], r[0], *r[2:]]), 409, some)
        self.apply("the third rule alone is removed", self.with_rules(lambda r: [r[0], r[1], r[3]]))
        self.check_routes(assets="no server")
        left = [self.routes(assets="no server")[i] for i in (0, 3, 7, 10)]
        self.refused("the remaining rules keep their order", self.with_rules(lambda r: [r[1], r[0], r[3]]), 409, left)
        self.refused("the removed rule does not come back", self.policy(), 409, left)
        bare = self.policy()
        for listener in bare["listeners"]:
            del listener["rules"]
        del bare["pools"][2]["sessionPersistence"]
        self.apply("the last rules and the cookie are removed", bare)
        for name, port, host in (("HTTPS", 443, self.cfg.shop), ("HTTP", 80, self.cfg.shop), ("the second host", 443, self.cfg.assets)):
            self.expect(name + " is on the empty default", port, host, "/", "no server")
        self.operator("Open the offer again")
        self.until("both replicas offer rules", lambda: self.offer(self.a) == self.offer(self.b) == "edit")

    def delivery(self):
        plan = self.policy()
        self.apply("the rules are saved and loaded", plan)
        old = self.leaf
        self.operator("Replace the content of the shop certificate: the same names and authority, a new key")

        def rotated():
            for api in (self.a, self.b):
                cert = self.certificates(api)[0]
                at = [p.get("state") for p in cert.get("places") or [] if p.get("ref") == self.cfg.lb]
                if not cert.get("fingerprint") or cert["fingerprint"].lower() == old[0] or at != ["CURRENT"]:
                    return False
            self.leaf = [cert["fingerprint"].lower(), old[1]]
            return True
        self.until("both appliances serve the new certificate", rotated)
        self.converge("the rotation edited no rule", plan)
        self.check_routes()

        with self.held():
            self.save("a change is saved through API B", self.policy(403), self.b)
            self.operator("Stop API B, keep it away for a minute, then start it. The drill saves through it until it is gone")
            turn, end = [503, 403], self.clock() + self.cfg.wait
            while True:
                status = self.write(self.policy(turn[0]), api=self.b)
                if status not in (0, 200, 404, 409):
                    raise Stop(f"saves during the restart: status {status}")
                if status == 0 and self.gone(self.b):
                    break
                if self.clock() >= end:
                    raise Stop("saves during the restart: API B was never away")
                if status == 200:  # a 409 is a save still at work: compare again, with the same change
                    turn.reverse()
                self.sleep(self.cfg.poll)
            self.ok("API B answers neither saves nor reads")
            saved = self.baseline(self.a)
            self.check(f"the change to {self.fixed(saved)} is saved and not loaded while API B is away", self.waiting(saved, self.a))

            def back():
                self.row(self.b)
                return True
            self.until("API B is back", back)
            self.seen = list(self.mine)
            saved = self.baseline(self.a)  # what was saved last, also when that was the save without an answer
            self.mine = [plain(saved)]
            self.check(f"the change to {self.fixed(saved)} still waits", self.waiting(saved, self.a))
        self.converge("what was saved last is loaded", saved)
        self.check_routes(fixed=self.fixed(saved))

    @staticmethod
    def fixed(spec):
        return f"fixed {spec['listeners'][1]['rules'][0]['status']}"

    def gone(self, api):
        """Three reads in a row get no answer."""
        for _ in range(3):
            try:
                self.row(api)
                return False
            except Unreachable:
                self.sleep(self.cfg.poll)
        return True

    def suspension(self):
        shop, change = self.cfg.shop, self.policy(403)
        self.apply("the rules are saved and loaded", self.policy())

        def loaded(lb):
            """What each appliance last loaded, as the SHA-256 of its HAProxy configuration."""
            return {a.get("serverId"): a.get("haproxyHash") for a in lb.get("appliances") or []}
        before = loaded(self.row(self.a)[1])
        self.check("the row says what each appliance has loaded", len(before) == 2 and all(before.values()))

        def both_read(status):
            return all((self.get(api, f"/project/{self.cfg.project}") or {}).get("status") == status for api in (self.a, self.b))

        def old():
            """Both appliances can take a change and have the configuration from before it, and its rule answers. False
            when one of them says nothing: the platform pauses the VMs."""
            try:
                if not self.waiting(change, self.a, self.b):
                    raise Stop("suspended: the waiting change was loaded, or the configuration changed")
                if any(loaded(self.row(api)[1]) != before for api in (self.a, self.b)):
                    raise Stop("suspended: an appliance loaded another configuration")
                if self.answering() != 2:
                    return False
                got = self.probe(443, shop, "/api/import", shop)[0]
            except SILENT:
                return False
            if got != "fixed 503":
                raise Stop(f"suspended: {got}, expected the rule from before the change")
            return True

        def synced():
            """One services sync, seen from before its start until after its end. False when that proves nothing."""
            self.until("both appliances can take the change and have the old rule", old)
            self.operator("Run a services sync: POST /api/v1/admin/job/external-service/sync?serviceId=" + self.service +
                          ". When it has answered, paste the answer here as one line")
            end, seen = self.clock() + self.cfg.wait, True
            while (answer := self.typed()) is None:
                if self.clock() >= end:
                    raise Stop("suspended: no answer of a services sync, so nothing is proven")
                self.sleep(self.cfg.poll)
                seen = old() and seen
            try:
                data = json.loads(answer)["data"]
                ready = data["serviceId"] == self.service and data["ready"] is True
            except (ValueError, KeyError, TypeError):
                ready = False
            return ready and old() and seen
        try:
            with self.held():
                self.save("a change is saved", change)
                self.until("the change waits for the appliances", lambda: self.waiting(change, self.a, self.b))
                self.operator("Suspend the project")
                self.until("both replicas read a suspended project", lambda: both_read("DISABLED"))
                self.until("health can still be read", lambda: self.act(self.b, "GET_HEALTH")[0] == 200)
                self.refused("a suspended project takes no edit", self.policy(), 409)
            self.until("a services sync ran with both appliances in reach and loaded nothing", synced,
                       "inconclusive: no sync answered ready while both appliances and the address answered all the time")
            self.check("the project was suspended all the time", both_read("DISABLED"))
        finally:
            self.operator("Enable the project, if it is suspended")
            self.until("both replicas read an active project", lambda: both_read("ENABLED"))
        self.converge("the change is loaded once the project is active", change)
        self.until("the address answers again", lambda: self.probe(443, shop, "/", shop)[0] in ("web-a", "web-b"))
        self.check_routes(fixed="fixed 403")


PHASES = {"access": Drill.access, "routes": Drill.phase_routes, "sessions": Drill.sessions, "health": Drill.phase_health,
          "offer": Drill.phase_offer, "delivery": Drill.delivery, "suspension": Drill.suspension}


def run(drill, phase):
    """The failed controls of one phase."""
    failed = []

    def step(fn, *args):
        try:
            fn(*args)
        except Stop as e:
            failed.append(str(e))
        except KeyboardInterrupt:
            failed.append("interrupted")
        except Exception as e:  # its text can quote an answer
            failed.append(type(e).__name__)
        return not failed
    drill.out(f"== {phase}")
    if step(drill.start):
        step(PHASES[phase], drill)
        step(drill.restore)
    for why in failed:
        drill.out(f"FAIL {phase}: {why}")
    return failed


def credential(name):
    """The value of name, or of the file name_FILE that only its owner can read."""
    path = os.environ.get(name + "_FILE")
    if path:
        with open(path, encoding="ascii") as f:
            mode = os.fstat(f.fileno()).st_mode
            if not stat.S_ISREG(mode) or mode & 0o077:
                raise SystemExit(f"{name}_FILE must be a file that only its owner can read (chmod 600)")
            value = f.read().strip()
    else:
        value = os.environ.get(name, "")
    if not re.fullmatch(r"[!-~]+", value):
        raise SystemExit(f"Set {name}_FILE or {name}")
    return value


def config():
    def need(name, shape=r"[^\s/]+"):
        value = os.environ.get("E2E_LB_" + name, "")
        if not re.fullmatch(shape, value):
            raise SystemExit(f"Set E2E_LB_{name} (see test/e2e/lb_http.md)")
        return value
    member, host = r"\d+:\d{1,5}", r"[a-z0-9-]+(\.[a-z0-9-]+)+"
    cfg = types.SimpleNamespace(
        project=need("DISPOSABLE_PROJECT"), lb=need("ID"), vip=need("VIP"), foreign_project=need("FOREIGN_PROJECT"),
        shop=need("SHOP_HOST", host), assets=need("ASSETS_HOST", host), shop_cert=need("SHOP_CERT"), assets_cert=need("ASSETS_CERT"),
        web_a=need("WEB_A", member), web_b=need("WEB_B", member), api=need("API_SERVER", member), ca=need("CA", ".+"),
        token=credential("E2E_LB_TOKEN"), reader=credential("E2E_LB_READER_TOKEN"), foreign=credential("E2E_LB_FOREIGN_TOKEN"),
        level=int(os.environ.get("E2E_LB_API_LEVEL", "12")), wait=int(os.environ.get("E2E_LB_WAIT", "1200")), poll=3)
    if cfg.wait < 1000:
        raise SystemExit("E2E_LB_WAIT must be 1000 or more: a services sync comes every 15 minutes")
    if cfg.foreign_project == cfg.project or len({cfg.token, cfg.reader, cfg.foreign}) != 3:
        raise SystemExit("The other project and the three tokens must differ")
    a, b = need("API_A", r"\S+").rstrip("/"), need("API_B", r"\S+").rstrip("/")
    if a == b:
        raise SystemExit("E2E_LB_API_A and E2E_LB_API_B must name two replicas, not one address for both")
    if len({s.partition(":")[0] for s in (cfg.web_a, cfg.web_b, cfg.api)}) != 3:
        raise SystemExit("E2E_LB_WEB_A, E2E_LB_WEB_B and E2E_LB_API_SERVER must be three servers")
    ca = os.environ.get("E2E_LB_API_CA") or None
    return cfg, API(a, ca), API(b, ca), Traffic(cfg.vip, cfg.ca)


def main(phases):
    if not phases or any(p not in PHASES for p in phases):
        raise SystemExit("usage: lb_http.py PHASE...  phases: " + " ".join(PHASES))
    try:
        drill = Drill(*config(), out=lambda line: print(line, flush=True))
    except OSError as e:
        raise SystemExit(f"{e.filename or 'E2E_LB_CA or E2E_LB_API_CA'}: {e.strerror}") from None
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    for phase in phases:
        if run(drill, phase):
            return 1
    print("all controls passed")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
