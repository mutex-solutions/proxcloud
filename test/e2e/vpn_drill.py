#!/usr/bin/env python3
"""Opt-in nested VPN drill. Setup, checkpoints and fixture format: vpn-drill.md."""
import argparse
import ipaddress
import json
import os
import re
import select
import socket
import stat
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from pathlib import Path

WAYS = ("tailscale", "headscale")
LIMIT = 2**20
INSTALL = 25 * 60
ROW_ID = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]{0,127}")
SIGN_IN = re.compile(r"https://login\.tailscale\.com/a/[A-Za-z0-9]{8,64}")


class Failure(Exception):
    pass


def require(ok):
    if not ok:
        raise Failure()


def row_id(value):
    require(isinstance(value, str) and ROW_ID.fullmatch(value))
    return value


def api_url(value):
    parts = urllib.parse.urlsplit(value)
    require(parts.scheme == "https" and parts.hostname and parts.username is None
            and parts.password is None and parts.path == "/api/v1" and not parts.query
            and not parts.fragment and not any(c.isspace() or c == "\\" for c in value))
    return value


def private_fixture(path):
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as f:
        s = os.fstat(f.fileno())
        require(stat.S_ISREG(s.st_mode) and s.st_uid == os.getuid() and not s.st_mode & 0o077)
        raw = f.read(LIMIT + 1)
    require(len(raw) <= LIMIT)
    return json.loads(raw)


def modes(case, configured):
    require(case in (*WAYS, "downgrade"))
    selected = tuple(way for way in WAYS if way in configured) if case == "downgrade" else (case,)
    require(selected and all(way in configured for way in selected))
    return selected


def wait(read, seconds, interval=3):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        result = read()
        if result:
            return result
        time.sleep(max(0, min(interval, end - time.monotonic())))
    raise Failure()


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


class API:
    def __init__(self, urls, tokens):
        self.urls = [api_url(url) for url in urls]
        require(len(self.urls) == 2 and len(set(self.urls)) == 2)
        self.tokens = tokens
        for role in ("operator", "operator_reader", "manager", "manage_only", "reader", "foreign"):
            token = tokens[role]
            require(isinstance(token, str) and re.fullmatch(r"[!-~]{1,8192}", token))
        require(len(set(tokens.values())) == len(tokens))
        self.opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())

    def call(self, method, path, *, role="manager", body=None, replica=0, expected=(200,)):
        req = urllib.request.Request(
            self.urls[replica] + path, method=method,
            data=None if body is None else json.dumps(body).encode(),
            headers={"Authorization": "Bearer " + self.tokens[role], "Content-Type": "application/json"},
        )
        # Cloud writes can block before replying; delete alone can take 20 minutes.
        cloud_write = method == "DELETE" or (
            method == "POST" and path.partition("?")[0].endswith(("/cloud", "/action"))
        )
        try:
            response = self.opener.open(req, timeout=25 * 60 if cloud_write else 30)
        except urllib.error.HTTPError as error:
            response = error
        with response:
            status = response.code
            require(status in expected)
            raw = response.read(LIMIT + 1)
            require(len(raw) <= LIMIT)
            if status >= 400:
                return status, raw, response.headers
            doc = json.loads(raw) if raw else {}
            return status, doc.get("data", doc), response.headers


def endpoint(spec):
    address, port = spec
    ip = ipaddress.IPv4Address(address)
    require(not (ip.is_unspecified or ip.is_loopback or ip.is_multicast or ip.is_link_local)
            and type(port) is int and 0 < port < 65536)
    return str(ip), port


def tcp(address, port):
    """A denied probe must not establish TCP, even to an unexpected service."""
    try:
        with socket.create_connection((address, port), timeout=2):
            return True
    except OSError:
        return False


def packet_set(probe, positive, negative):
    require(positive and negative and set(positive).isdisjoint(negative))
    require(all(probe(*target) for target in positive))
    require(not any(probe(*target) for target in negative))
    require(all(probe(*target) for target in positive))


class Drill:
    def __init__(self, cfg, case):
        self.cfg = cfg
        self.ways = modes(case, cfg["ways"])
        self.project, self.foreign = map(row_id, (cfg["project"], cfg["foreign_project"]))
        require(self.project != self.foreign and cfg["disposable"] is True)
        self.api = API(cfg["apis"], cfg["tokens"])
        self.observer = Path(cfg["observer"])
        require(self.observer.is_absolute() and self.observer.is_file())
        self.made = {}
        self.enabled = set()
        self.cases = {}
        self.current = "setup"
        self.started = time.monotonic()
        for way in self.ways:
            f = cfg["ways"][way]
            topologies = ("evpn",) if case == "downgrade" or way == "headscale" else ("simple", "evpn")
            self.cases[way] = [f[t] for t in topologies]
            for topology, net in zip(topologies, self.cases[way]):
                row_id(net["service"])
                for key in ("a", "b", "c", "foreign") if topology == "evpn" else ("a", "foreign"):
                    row_id(net[key])
                    endpoint(net["targets"][key])
                if "customer_gateway" in net:
                    row_id(net["customer_gateway"])
                endpoint(net["targets"]["infra"])
            if case != "downgrade" and way == "tailscale":
                require(f["auth_key"].startswith("tskey-auth-") and f["oauth_secret"].startswith("tskey-client-"))
            if case != "downgrade" and way == "headscale":
                require(set(f["idps"]) == {"google", "microsoft", "github", "oidc"})
            if way == "headscale":
                row_id(f["public_network"])

    def emit(self, state):
        print(f"{self.current} {state} {time.monotonic() - self.started:.1f}s", flush=True)

    def begin(self, name):
        self.current, self.started = name, time.monotonic()

    def checkpoint(self, name):
        self.begin(name)
        self.emit("WAIT")
        require(sys.stdin.isatty() and select.select([sys.stdin], [], [], INSTALL)[0]
                and sys.stdin.readline() == "\n")

    def observe(self, name, **facts):
        # The lab observer reads only local lab state; no bearer, link, or app secret is passed to it.
        data = {"project": self.project, "foreignProject": self.foreign, **facts}
        with open(os.devnull, "wb") as discard:
            result = subprocess.run([self.observer, name], input=json.dumps(data).encode(),
                                    stdout=subprocess.PIPE, stderr=discard, timeout=30, check=True,
                                    env={"PATH": os.defpath})
        require(len(result.stdout) <= 4096)
        return json.loads(result.stdout)

    def call(self, method, path, **kw):
        return self.api.call(method, path, **kw)[1]

    def path(self, suffix, project=None):
        return f"/project/{project or self.project}/{suffix}"

    def row(self, rid, project=None, replica=0):
        status, data, _ = self.api.call("GET", self.path(f"cloud/{row_id(rid)}", project),
                                        replica=replica, role="foreign" if project == self.foreign else "manager",
                                        expected=(200, 404))
        return data if status == 200 else None

    def network(self, rid, project, service):
        row = self.row(rid, project)
        require(row and (row.get("id"), row.get("projectId"), row.get("serviceId"), row.get("type"))
                == (rid, project, service, "NETWORK"))
        net = row["data"]["network"]
        return {ipaddress.IPv4Network(cidr) for cidr in [net.get("cidr"), *net.get("subnets", []),
                *(s["cidr"] for s in net.get("subnetDetails", []))] if cidr}

    def verify_networks(self, f):
        ids = [f[key] for key in ("a", "b", "c", "foreign", "customer_gateway") if key in f]
        require(len(ids) == len(set(ids)))
        for key in ("a", "b", "c", "foreign", "customer_gateway"):
            if key not in f:
                continue
            project = self.foreign if key == "foreign" else self.project
            nets = self.network(f[key], project, f["service"])
            if key != "customer_gateway":
                address, _ = endpoint(f["targets"][key])
                require(any(ipaddress.IPv4Address(address) in net for net in nets))

    def offers(self, replica=0):
        return {offer["name"]: offer for offer in self.call("GET", self.path("apps"), replica=replica)["apps"]}

    def offer(self, way, enabled, role="operator"):
        status, _, _ = self.api.call("PUT", f"/admin/apps/vpn-{way}", role=role,
                                      body={"enabled": enabled}, expected=(200, 204, 403))
        if status != 403 and enabled:
            self.enabled.add(way)
        require((status == 403) == (role == "operator_reader"))

    def body(self, way, f, values=None, version=None):
        data = {"app": f"vpn-{way}", "version": version or self.offers()[f"vpn-{way}"]["version"],
                "name": "vpn-drill-" + uuid.uuid4().hex[:16], "networkId": f["a"],
                "values": {**(values or {}), "networks": [f["a"], *([f["b"]] if "b" in f else [])]}}
        if way == "headscale":
            data["publicNetworkId"] = self.cfg["ways"][way]["public_network"]
        return {"type": "APP", "serviceId": f["service"], "data": data}

    def owns(self, row, rid, facts):
        return row and (row.get("id"), row.get("projectId"), row.get("type"), row.get("serviceId")) == (
            rid, self.project, "APP", facts["serviceId"]) and all(
                row.get("data", {}).get("app", {}).get(k) == facts[k] for k in ("name", "app"))

    def create(self, body, expected=(202,), role="manager"):
        service = row_id(body["serviceId"])
        status, row, _ = self.api.call("POST", self.path(f"cloud?serviceId={service}"), role=role,
                                       body={"type": "APP", "data": body["data"]}, expected=(*expected, 202))
        rid = None
        if status == 202:
            rid = row_id(row["id"])
            facts = {"serviceId": body["serviceId"], **{k: body["data"][k] for k in ("name", "app")}}
            require(rid not in self.made and self.owns(row, rid, facts))
            self.made[rid] = facts
        require(status in expected)
        return rid

    def detail(self, rid, replica=0):
        return self.call("GET", self.path(f"apps/{rid}"), replica=replica)

    def running(self, rid, replica=1):
        def read():
            detail = self.detail(rid, replica)
            row = detail["resource"]
            require(self.owns(row, rid, self.made[rid]))
            state = row["data"]["app"]["status"]
            require(state not in ("FAILED", "DELETING"))
            return detail if state == "RUNNING" else None
        return wait(read, INSTALL)

    def change(self, rid, **values):
        current = self.detail(rid)["resource"]["data"]["app"]["values"]
        self.call("POST", self.path(f"cloud/{rid}/action"), expected=(202,),
                  body={"action": "SET_VALUES", "data": {"values": {**current, **values}}})
        return self.running(rid)

    def status(self, rid, replica=0, role="manager"):
        _, body, headers = self.api.call("GET", self.path(f"apps/{rid}/vpn/status"), replica=replica, role=role)
        require(headers.get("Cache-Control") == "no-store" and not SIGN_IN.search(json.dumps(body)))
        return body

    def signin(self, rid, mode="open", expected_node=None):
        body = {"mode": mode, "operationId": str(uuid.uuid4())}
        if expected_node:
            body["expectedNodeId"] = expected_node
        _, result, headers = self.api.call("POST", self.path(f"apps/{rid}/vpn/sign-in"), body=body,
                                           replica=1, role="manage_only")
        require(headers.get("Cache-Control") == "no-store" and set(result) == {"url"} and SIGN_IN.fullmatch(result["url"]))

    def joined(self, rid, expiry=None):
        def read():
            s = self.status(rid, replica=1)
            return s if s["state"] == "joined" and s["routes"] and all(
                r["state"] == "approved" for r in s["routes"]) else None
        s = wait(read, 180)
        if expiry:
            require(s["expiry"]["state"] == expiry and ("at" in s["expiry"]) == (expiry == "enabled"))
        return s

    def access(self, rid, way, body):
        reads = [f"apps/{rid}", f"cloud/{rid}"]
        writes = [("POST", f"apps/{rid}/reveal", {"what": "log"}),
                  ("POST", f"cloud/{rid}/action", {"action": "SET_VALUES", "data": {"values": body["data"]["values"]}}),
                  ("DELETE", f"cloud/{rid}?type=APP", None)]
        if way == "tailscale":
            reads.append(f"apps/{rid}/vpn/status")
            writes.append(("POST", f"apps/{rid}/vpn/sign-in", {"mode": "open", "operationId": str(uuid.uuid4())}))
        check = {k: body[k] for k in ("serviceId", "data")}
        self.call("GET", self.path("apps"), role="reader")
        for path in reads:
            self.call("GET", self.path(path), role="reader")
        before = self.observe("guest_commands", app=rid)
        require(type(before) is int and before > 0)
        for path in reads:
            self.call("GET", self.path(path, self.foreign), role="foreign", expected=(404,))
        for method, path, payload in writes:
            self.call(method, self.path(path), role="reader", body=payload, expected=(403,))
            self.call(method, self.path(path, self.foreign), role="foreign", body=payload, expected=(404,))
        self.call("POST", self.path("apps/check"), role="reader", body=check, expected=(403,))
        self.create(body, (403,), role="reader")
        self.call("POST", self.path(f"apps/{rid}/reveal"), role="manage_only",
                  body={"what": "log"}, expected=(403,))
        if way == "headscale":
            self.call("POST", self.path("apps/check"), role="manage_only", body=check, expected=(403,))
            self.create(body, (403,), role="manage_only")
        require(before == self.observe("guest_commands", app=rid))

    def packets(self, f, way, positive=("a",), negative=("c", "foreign", "infra"), client="default"):
        def probe(address, port):
            prefix = self.cfg["ways"][way].get("probe_prefixes", {}).get(client, [])
            if not prefix:
                return tcp(address, port)
            result = subprocess.run([*prefix, sys.executable, str(Path(__file__).resolve()), "_tcp", address, str(port)],
                                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=8,
                                    env={"PATH": os.defpath})
            require(result.returncode in (0, 1))
            return result.returncode == 0
        packet_set(probe, [endpoint(f["targets"][k]) for k in positive],
                   [endpoint(f["targets"][k]) for k in negative])

    def preflight(self, f, body):
        check = {k: body[k] for k in ("serviceId", "data")}
        snapshot = self.inventory()
        for key in ("foreign", "customer_gateway"):
            if key in f:
                for override in ({"networkId": f[key]}, {"values": {**body["data"]["values"], "networks": [f[key]]}}):
                    self.create({**body, "data": {**body["data"], **override}}, (400, 409))
        require(snapshot == self.inventory())
        self.checkpoint("missing-prerequisite")
        offer = self.offers()[body["data"]["app"]]
        require(any(location["serviceId"] == f["service"] and not location["ready"] and location["why"]
                    for location in offer["locations"]))
        self.create(body, (400, 409, 503))
        require(snapshot == self.inventory())
        self.emit("PASS")
        self.checkpoint("prerequisite-restored")
        require(not self.call("POST", self.path("apps/check"), body=check)["problems"])
        self.emit("PASS")
        for case in ("firewall-off", "firewall-unreadable"):
            self.checkpoint(case)
            snapshot = self.inventory()
            result = self.call("POST", self.path("apps/check"), body=check, expected=(200, 400, 409, 503))
            reason = result if isinstance(result, bytes) else json.dumps(result).encode()
            require(b"firewall" in reason.lower())
            self.create(body, (400, 409, 503))
            require(snapshot == self.inventory())
            self.emit("PASS")
        self.checkpoint("firewall-restored")
        require(not self.call("POST", self.path("apps/check"), body=check)["problems"])
        self.emit("PASS")

    def inventory(self):
        counts = self.observe("inventory")
        require(set(counts) == {"apps", "instances", "jobs", "vms", "disks", "addresses", "dns", "certificates"}
                and all(type(count) is int and count >= 0 for count in counts.values()))
        return counts

    def headscale_checks(self, rid, f):
        self.checkpoint("headscale-missing-rule")
        detail = self.detail(rid)
        require(detail["links"] and any(route["state"] == "no_rule" for route in detail["vpn"]["policy"]))
        self.emit("PASS")
        self.checkpoint("headscale-dns-clash")
        wait(lambda: not self.detail(rid, 1).get("links"), 120)
        self.emit("PASS")
        self.checkpoint("headscale-dns-ready")
        wait(lambda: self.detail(rid, 1).get("links"), 120)
        self.emit("PASS")
        before = self.tls_pair(rid)
        self.checkpoint("headscale-cert-rollover")
        after = self.tls_pair(rid)
        require(all(old != new for old, new in zip(before, after)))
        self.packets(f, "headscale", ("a", "b"))
        self.emit("PASS")
        self.checkpoint("headscale-bad-cert-key-timer")
        require(self.tls_pair(rid) == after and self.observe("key_rotation", app=rid) is True)
        self.packets(f, "headscale", ("a", "b"))
        self.emit("PASS")

    def tls_pair(self, rid):
        pair = self.observe("tls_pair", app=rid)
        require(isinstance(pair, list) and len(pair) == 2 and all(re.fullmatch(r"[0-9a-f]{64}", h) for h in pair))
        return pair

    def remove(self, rid):
        facts = self.made[rid]
        row = self.row(rid)
        if row is not None:
            require(self.owns(row, rid, facts))
            self.call("DELETE", self.path(f"cloud/{rid}?type=APP"), expected=(200, 202, 204))
        wait(lambda: self.row(rid, replica=1) is None and self.observe(
            "app_gone", app=rid, name=facts["name"], serviceId=facts["serviceId"]) is True, 120)
        del self.made[rid]

    def ordinary(self, way, f):
        cfg = self.cfg["ways"][way]
        values = {} if way == "tailscale" else cfg["none"]
        body = self.body(way, f, values)
        self.verify_networks(f)
        self.preflight(f, body)
        self.begin(f"{way}-install")
        rid = self.create(body, role="manage_only" if way == "tailscale" else "manager")
        self.running(rid)
        self.access(rid, way, body)
        require(self.observe("unconnected_control", app=rid, way=way) is True)
        self.emit("PASS")
        if way == "tailscale":
            s = self.status(rid, role="reader")
            require(s["state"] == "needs_login" and not s["canSignIn"] and "nodeId" not in s)
            self.signin(rid)
            self.checkpoint("tailscale-device-approval")
            wait(lambda: self.status(rid)["state"] == "needs_device_approval", 60)
            self.emit("PASS")
            self.checkpoint("tailscale-route-approval")
            wait(lambda: any(r["state"] == "pending" for r in self.status(rid)["routes"]), 60)
            self.emit("PASS")
            self.checkpoint("tailscale-approved")
            s = self.joined(rid, "enabled")
            self.packets(f, way, ("a", "b") if "b" in f else ("a",), ("c", "foreign", "infra") if "b" in f else ("foreign", "infra"))
            self.change(rid, networks=body["data"]["values"]["networks"])
            self.checkpoint("tailscale-rebooted")
            require(self.joined(rid)["nodeId"] == s["nodeId"])
            self.emit("PASS")
        else:
            _, login, headers = self.api.call("POST", self.path(f"apps/{rid}/reveal"), body={"what": "logins"})
            require(headers.get("Cache-Control") == "no-store" and login["logins"] and login["logins"][0]["password"])
            del login
            self.checkpoint("headscale-connected")
            for client in ("direct", "relay"):
                self.packets(f, way, ("a", "b"), client=client)
                require(self.observe("headscale_path", app=rid, client=client) == client)
            self.emit("PASS")
            self.headscale_checks(rid, f)
        if "b" in f:
            prior = set(self.detail(rid, 1)["vpn"]["appliedCidrs"])
            self.checkpoint("evpn-add-subnet")

            def drifted():
                applied = set(self.detail(rid, 1)["vpn"]["appliedCidrs"])
                current = {str(net) for key in ("a", "b") for net in self.network(f[key], self.project, f["service"])}
                return prior < current and applied == current
            wait(drifted, 300)
            self.emit("PASS")
            self.checkpoint("evpn-before-shrink")
            self.change(rid, networks=[f["a"]])
            self.packets(f, way, negative=("b", "c", "foreign", "infra"))
            require(self.observe("shrink", app=rid, network=f["b"]) is True)
            self.emit("PASS")
        self.checkpoint("replica-failover")
        self.running(rid)
        require(self.observe("replica_failover", app=rid) is True)
        self.emit("PASS")
        self.checkpoint("suspended")
        count = self.observe("guest_commands", app=rid)
        if way == "tailscale":
            require(self.status(rid, replica=1)["state"] != "joined")
            self.call("POST", self.path(f"apps/{rid}/vpn/sign-in"), expected=(409,),
                      body={"mode": "open", "operationId": str(uuid.uuid4())})
        else:
            self.detail(rid, replica=1)
        require(count == self.observe("guest_commands", app=rid) and self.observe("suspended", app=rid) is True)
        self.emit("PASS")
        self.checkpoint("resumed")
        self.running(rid)
        denied = ("b", "c", "foreign", "infra") if "b" in f else ("foreign", "infra")
        self.packets(f, way, negative=denied)
        self.emit("PASS")
        self.begin(f"{way}-disabled")
        another = self.body(way, f, values)
        self.offer(way, False)
        require(all(f"vpn-{way}" not in self.offers(replica) for replica in (0, 1)))
        self.create(another, (404,))
        self.running(rid)
        self.packets(f, way, negative=denied)
        self.offer(way, True)
        self.emit("PASS")
        self.checkpoint("billing-and-secret-scan")
        require(self.observe("billing", app=rid, way=way) is True
                and self.observe("no_secret_leaks", app=rid, way=way) is True)
        _, log, headers = self.api.call("POST", self.path(f"apps/{rid}/reveal"), body={"what": "log"})
        require(headers.get("Cache-Control") == "no-store" and log.get("log") and not SIGN_IN.search(log["log"]))
        self.emit("PASS")
        if way == "headscale":
            self.checkpoint("headscale-dns-delete-failure")
            require(self.owns(self.row(rid), rid, self.made[rid]))
            self.call("DELETE", self.path(f"cloud/{rid}?type=APP"), expected=(409,))
            require(self.observe("dns_address_held", app=rid) is True)
            self.emit("PASS")
            self.checkpoint("headscale-dns-restored")
        self.remove(rid)
        self.emit("PASS")

    def alternatives(self, way, f):
        cfg = self.cfg["ways"][way]
        if way == "tailscale":
            for case, values in (("tailscale-auth-key", {"key": cfg["auth_key"]}),
                                 ("tailscale-oauth", {"key": cfg["oauth_secret"], "prepared": True}),
                                 ("tailscale-fallback", {"prepared": True})):
                self.begin(case)
                if "key" in values:
                    values["join"] = "key"
                rid = self.create(self.body(way, f, values), role="manage_only")
                self.running(rid)
                if case == "tailscale-fallback":
                    self.signin(rid, "without-rule")
                self.checkpoint(case)
                s = self.joined(rid, "disabled" if case == "tailscale-oauth" else None)
                if case == "tailscale-fallback":
                    self.signin(rid, "other-account", s["nodeId"])
                    self.checkpoint("tailscale-other-account")
                    require(self.joined(rid)["nodeId"] != s["nodeId"])
                self.packets(f, way, ("a", "b"))
                self.remove(rid)
                self.emit("PASS")
        else:
            for provider, values in cfg["idps"].items():
                self.begin(f"headscale-{provider}")
                rid = self.create(self.body(way, f, {**values, "signIn": provider}))
                self.checkpoint(f"headscale-{provider}")
                self.running(rid)
                self.packets(f, way, ("a", "b"))
                require(self.observe("idp_controls", app=rid, provider=provider) is True)
                self.change(rid, people=cfg["remaining_people"][provider])
                require(self.observe("idp_revocation", app=rid, provider=provider) is True)
                self.remove(rid)
                self.emit("PASS")

    def downgrade(self):
        installed = {}
        for way, (f,) in self.cases.items():
            self.verify_networks(f)
            rid = self.create(self.body(way, f, self.cfg["ways"][way].get("none")))
            detail = self.running(rid)
            role, = detail["resource"]["data"]["app"]["roles"]
            server = row_id(role["serverRowId"])
            row = self.row(server)
            require(row and row["type"] == "SERVER" and row["projectId"] == self.project and row["serviceId"] == f["service"])
            target, _ = endpoint(f["targets"]["b"])
            cidr, = [net for net in self.network(f["b"], self.project, f["service"]) if ipaddress.IPv4Address(target) in net]
            installed[way] = rid, server, row["externalId"], cidr, f
            self.checkpoint(f"downgrade-connect-{way}")
            self.packets(f, way, ("a", "b"))
            self.emit("PASS")
        self.checkpoint("downgrade-old-writer")
        self.call("GET", self.path("apps"), expected=(404,))
        for way, (_, server, vm, _, f) in installed.items():
            row = self.row(server)
            require(row and (row["id"], row["type"], row["projectId"], row["serviceId"], row["externalId"])
                    == (server, "SERVER", self.project, f["service"], vm))
            self.packets(f, way, ("a", "b"))
        self.emit("PASS")
        self.checkpoint("downgrade-recycle-target")
        for way, (rid, _, _, cidr, f) in installed.items():
            require(self.row(f["b"]) is None)
            reused = row_id(self.observe("reused_network_id", app=rid, network=f["b"]))
            require(reused != f["b"] and cidr in self.network(reused, self.foreign, f["service"]))
            self.packets(f, way, negative=("b", "c", "foreign", "infra"))
        self.emit("PASS")
        self.checkpoint("downgrade-restored")
        for way, (rid, _, _, _, f) in installed.items():
            expected = {str(net) for net in self.network(f["a"], self.project, f["service"])}
            wait(lambda: set(self.detail(rid, 1)["vpn"]["appliedCidrs"]) == expected, 300)
            self.packets(f, way, negative=("b", "c", "foreign", "infra"))
        self.emit("PASS")

    def run(self, case):
        for project, role in ((self.project, "manager"), (self.foreign, "foreign")):
            row = self.call("GET", f"/project/{project}", role=role)
            require(row["id"] == project and row["name"].startswith("vpn-drill-"))
        self.begin("default-off")
        require(not any(f"vpn-{way}" in self.offers(replica) for replica in (0, 1) for way in WAYS))
        catalogue = self.call("GET", "/admin/apps", role="operator_reader")
        entries = catalogue["apps"] if isinstance(catalogue, dict) else catalogue
        admin = {app["name"]: app for app in entries}
        require(all(not admin.get(f"vpn-{way}", {}).get("enabled") for way in WAYS))
        require(self.observe("upgrade_baseline") is True)
        snapshot = self.inventory()
        for way in self.ways:
            f = self.cases[way][0]
            self.verify_networks(f)
            self.create(self.body(way, f, self.cfg["ways"][way].get("none"), admin[f"vpn-{way}"]["version"]), (404,))
        require(snapshot == self.inventory())
        self.emit("PASS")
        for way in self.ways:
            self.begin(f"enable-{way}")
            self.offer(way, True, role="operator_reader")
            self.offer(way, True)
            require(all({name for name in self.offers(replica) if name in {"vpn-tailscale", "vpn-headscale"}}
                        == {f"vpn-{w}" for w in self.enabled} for replica in (0, 1)))
            self.emit("PASS")
        if case == "downgrade":
            self.downgrade()
        else:
            for f in self.cases[case]:
                self.ordinary(case, f)
            self.alternatives(case, self.cases[case][-1])
            self.checkpoint("project-and-org-teardown")
            require(self.observe("teardown", way=case) is True)
            self.emit("PASS")

    def cleanup(self):
        self.begin("cleanup")
        ok = True
        for rid in list(reversed(self.made)):
            try:
                self.remove(rid)
            except Exception:
                ok = False
        for way in self.enabled:
            try:
                self.offer(way, False, role="operator")
            except Exception:
                ok = False
        self.emit("PASS" if ok else "FAIL")
        return ok


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("case", choices=(*WAYS, "downgrade"))
    parser.add_argument("--fixture", required=True, help="owner-only local JSON file")
    args = parser.parse_args(argv)
    drill = None
    ok = False
    try:
        drill = Drill(private_fixture(args.fixture), args.case)
        drill.run(args.case)
        ok = True
    except (Exception, KeyboardInterrupt):
        # Exception strings may hold credentials, provider bodies, paths or sign-in links.
        if drill:
            drill.emit("FAIL")
        else:
            print("setup FAIL 0.0s", flush=True)
    finally:
        if drill:
            ok = drill.cleanup() and ok
    return 0 if ok else 1


if __name__ == "__main__":
    if len(sys.argv) == 4 and sys.argv[1] == "_tcp":
        sys.exit(0 if tcp(sys.argv[2], int(sys.argv[3])) else 1)
    sys.exit(main(sys.argv[1:]))
