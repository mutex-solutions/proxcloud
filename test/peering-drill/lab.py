"""What the points of drill.py stand on: the config, the portal's API, the nodes by ssh, the servers and their probes, the
tunnel, and the removal of everything the drill made."""
import collections
import concurrent.futures
import contextlib
import datetime
import importlib.util
import ipaddress
import json
import os
import pathlib
import re
import secrets
import shlex
import ssl
import subprocess
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request

HERE = pathlib.Path(__file__).resolve().parent
PREFIX = "peerdrill-"
GUEST = "/opt/peerdrill.py"
PORT = 7000        # the listener of guest.py
NODE_PORT = 30080  # the service in the Kubernetes cluster
SCRIPT = "/usr/local/sbin/proxcloud-snat-cleanup.py"
TIMER = "proxcloud-snat-cleanup.timer"
PASS = "proxcloud-snat-cleanup.service"
# The timed jobs that bring a project's firewall rules in line with its networks, by the names of their locks.
SYNC_JOBS = ("servicesSync", "pveTaskPoll")
HOOKS = ("old", "new", "stop_replica", "start_replica", "sql", "block", "unblock", "nat_one", "nat_both", "nat_off", "site2_off", "site2_on")
Answer = collections.namedtuple("Answer", "status data text")


class Failed(Exception):
    """The lab did not do what the point asks for."""


class NoRedirect(urllib.request.HTTPRedirectHandler):
    """A redirect would take the credentials of a request to another address."""

    def redirect_request(self, *args, **kw):
        return None


class Unrun(Exception):
    """A probe or a step could not run. That is a failed point too: it proves nothing."""


def need(ok, what):
    if not ok:
        raise Failed(what)
    return ok


def until(probe, seconds, what, every=3):
    """The first true answer of probe. A probe that cannot run yet is asked again, and its reason is told at the end."""
    end, last = time.monotonic() + seconds, None
    while True:
        try:
            got, last = probe(), None
            if got:
                return got
        except Unrun as e:
            last = e
        if time.monotonic() > end:
            raise Unrun(f"{what}: {last}") if last else Failed(f"not within {seconds} s: {what}")
        time.sleep(every)


def load_config(path, part):
    """The config file, checked before anything is touched. README.md describes it."""
    with open(path, encoding="utf-8") as f:
        config = json.load(f)
    missing = [k for k in ("api", "operator_key", "sign_in", "customers", "person", "sites") if not config.get(k)]
    customers = config.get("customers") or {}
    for name, at, keys in (("sign_in", config.get("sign_in"), ("token_url", "client_id")),
                           ("person", config.get("person"), ("user_id", "access_token", "refresh_token")),
                           *((f"customers.{k}", customers.get(k), ("user_id", "organization", "refresh_token")) for k in "ABC")):
        missing += [f"{name}.{k}" for k in keys if not (at or {}).get(k)]
    sites = config.get("sites") or []
    for i, site in enumerate(sites):
        missing += [f"sites[{i}].{k}" for k in ("service", "nodes", "flavor", "image", "closed") if not site.get(k) and not (i == 2 and k in ("flavor", "image", "closed"))]
        if part != "same":
            missing += [f"sites[{i}].{k}" for k in ("gateway", "uplink") if not site.get(k)]
    if missing:
        raise SystemExit("the config lacks " + ", ".join(missing))
    if len(config["api"]) != 2:
        raise SystemExit("the config needs the addresses of two replicas (api)")
    if not all(url.startswith("https://") for url in (*config["api"], config["sign_in"]["token_url"])):
        raise SystemExit("api and sign_in.token_url need https: keys and sessions go there")
    if len({customers[k]["organization"] for k in "ABC"}) != 3 or len({p["user_id"] for p in (config["person"], *(customers[k] for k in "ABC"))}) != 4:
        raise SystemExit("customers A, B and C need an organization each, and they and the person are four people")
    if part != "same" and len(sites) < 2:
        raise SystemExit("two locations are needed (sites). Without a second cluster use --part same")
    unknown = set(config.get("hooks") or {}) - set(HOOKS)
    if unknown:
        raise SystemExit("unknown hooks: " + ", ".join(sorted(unknown)))
    return config


def secrets_of(config):
    token = config["person"]["access_token"]
    return [*config["operator_key"].split("."), token, *token.split("."), *(p["refresh_token"] for p in (config["person"], *config["customers"].values()))]


def networks(text):
    return [ipaddress.ip_network(part) for part in text.split(",")]


def overlaps(a, b):
    return any(x.overlaps(y) for x in a for y in b)


def plain(rules):
    """Firewall rules without what Proxmox counts anew at each change."""
    return [{k: v for k, v in r.items() if k not in ("pos", "digest")} for r in rules]


class Lab:
    def __init__(self, config):
        self.config, self.sites = config, config["sites"]
        self.secrets = set(secrets_of(config))
        self.run = PREFIX + secrets.token_hex(3)  # no other run has it, also not one that started at the same moment
        self.projects, self.nets, self.servers, self.allowed = {}, {}, {}, set()
        self.kube = None
        self.asked = {}          # {name: (organization, IDs of all projects before)} of each project whose request has no answer
        self.was = {}            # {provider: whether peering was on before the drill changed it}
        self.gateways_made, self.commanded = [], set()
        self.owed = {}           # {what: how to put it back}
        self.access = {}
        self.scratch = None
        self.opener = urllib.request.build_opener(NoRedirect, urllib.request.HTTPSHandler(context=ssl.create_default_context(cafile=config.get("ca"))))
        spec = importlib.util.spec_from_file_location("seed_operator", HERE.parents[1] / "deploy/seed/seed-operator.py")
        seed = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(seed)
        self.sign = seed.sigv4_headers

    # --- output, hooks, nodes ---

    def say(self, text):
        for secret in sorted(self.secrets, key=len, reverse=True):
            text = text.replace(secret, "***")
        print(text, flush=True)

    def hook(self, name, stdin=None):
        """A step that only the lab knows: a command of the config."""
        self.hooked(name)
        try:
            done = subprocess.run(self.config["hooks"][name], input=stdin, capture_output=True, text=True, timeout=1800)
        except (OSError, subprocess.TimeoutExpired) as e:
            raise Unrun(f"hook {name}: {type(e).__name__}") from None
        if done.returncode:
            raise Unrun(f"hook {name} ended with {done.returncode}: {done.stderr.strip()[-300:]}")
        return done.stdout

    def hooked(self, *names):
        """Refuses when the config lacks one of these hooks."""
        missing = [name for name in names if not (self.config.get("hooks") or {}).get(name)]
        if missing:
            raise Unrun("the config has no hook " + ", ".join(missing))

    def ssh(self, site, node, command, stdin=None, timeout=180, check=True):
        """The output of a root command on a node. With check=False the finished process."""
        argv = ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15", site["nodes"][node], command]
        try:
            done = subprocess.run(argv, input=stdin, capture_output=True, text=True, timeout=timeout)
        except (OSError, subprocess.TimeoutExpired) as e:
            raise Unrun(f"ssh to {node}: {type(e).__name__}") from None
        if done.returncode == 255 or check and done.returncode:
            raise Unrun(f"on {node}: {command[:80]!r} ended with {done.returncode}: {(done.stderr or done.stdout).strip()[-300:]}")
        return done.stdout if check else done

    def pve(self, site, path, *args):
        """A read of the Proxmox API as root, on any node that answers."""
        for node in site["nodes"]:
            try:
                return json.loads(self.ssh(site, node, shlex.join(["pvesh", "get", path, *args, "--output-format", "json"])))
            except (Unrun, ValueError) as e:
                last = e
        raise Unrun(f"Proxmox did not answer {path}: {last}")

    # --- the portal ---

    def session(self, who="person"):
        """The browser session of a customer (A, B, C) or of the person: an access token that lives for minutes."""
        token, good = self.access.get(who, ("", 0))
        if time.time() > good:
            owner, sign_in = self.config["person"] if who == "person" else self.config["customers"][who], self.config["sign_in"]
            form = {"grant_type": "refresh_token", "client_id": sign_in["client_id"], "refresh_token": owner["refresh_token"]}
            try:
                with self.opener.open(sign_in["token_url"], urllib.parse.urlencode(form).encode(), timeout=30) as res:
                    got = json.load(res)
            except (OSError, ValueError) as e:
                raise Unrun(f"the session of {who} could not be renewed: {type(e).__name__}. Put a new refresh_token in the config") from None
            owner["refresh_token"], token = got.get("refresh_token", owner["refresh_token"]), got["access_token"]
            self.access[who] = token, time.time() + got.get("expires_in", 60) - 30
            self.secrets |= {token, owner["refresh_token"]}
        return token

    def call(self, method, path, body=None, who=None, replica=0, service=None):
        """One request. who is a bearer token; None = the operator's key."""
        url = self.config["api"][replica].rstrip("/") + path
        data = json.dumps(body).encode() if body is not None else b""
        if who is None:
            stamp = datetime.datetime.now(datetime.timezone.utc).strftime("%Y%m%dT%H%M%SZ")
            headers = self.sign(method, url, data, *self.config["operator_key"].split("."), stamp)
        else:
            headers = {"Authorization": "Bearer " + who}
        headers["Content-Type"] = "application/json"
        if service:
            headers["x-service-id"] = service
        request = urllib.request.Request(url, method=method, data=data or None, headers=headers)
        try:
            with self.opener.open(request, timeout=900) as res:
                status, raw = res.status, res.read()
        except urllib.error.HTTPError as e:
            status, raw = e.code, e.read()
        except OSError as e:
            raise Unrun(f"{method} {path}: {type(e).__name__}") from None
        try:
            doc = json.loads(raw) if raw else {}
        except ValueError:
            doc = {}
        if status in (401, 502, 504) or 300 <= status < 400:
            raise Unrun(f"{method} {path}: {status}")
        return Answer(status, doc.get("data", doc) if isinstance(doc, dict) else doc, json.dumps(doc.get("errors", "")) if isinstance(doc, dict) else "")

    def ok(self, *args, **kw):
        got = self.call(*args, **kw)
        if not 200 <= got.status < 300:
            raise Unrun(f"{args[0]} {args[1]}: {got.status} {got.text[:300]}")
        return got.data

    def answers(self):
        """Waits until both replicas answer, for example after another version was started."""
        for replica in (0, 1):
            until(lambda: self.ok("GET", "/admin/service/" + self.sites[0]["service"], replica=replica), 600, f"replica {replica} answers")

    def sync(self):
        self.ok("POST", "/admin/job/external-service/sync")

    def service(self, site):
        return self.ok("GET", "/admin/service/" + site["service"])

    def pool(self, site):
        return self.service(site)["config"]["network"]["cidrPool"]

    # --- projects, networks, servers ---

    def project(self, key):
        """A project of its own, made at first use: A, E, G of customer A, C of customer C, all others of customer B."""
        if key not in self.projects:
            owner = "A" if key in "AEG" else "C" if key == "C" else "B"
            # Each request has a name of its own, so a second try does not hide what became of the first.
            customer, name = self.config["customers"][owner], f"{self.run}-{key.lower()}-{secrets.token_hex(2)}"
            self.asked[name] = customer["organization"], {r["id"] for r in self.ok("GET", "/admin/project")}
            # Without a provider first: the answer has the ID, so a failure of the next steps leaves nothing unknown.
            made = self.ok("POST", "/admin/project", {"projectName": name, "organizationId": customer["organization"], "userIds": [customer["user_id"]]})
            p = self.projects[key] = {"id": made["id"], "key": key}
            del self.asked[name]
            self.ok("PUT", f"/admin/project/{p['id']}/quota", {"servers": 20, "vcpus": 80, "ramMb": 102400, "diskGb": 2000, "networks": 40})
            p["token"] = self.ok("POST", f"/project/{p['id']}/access-tokens", {"name": "drill", "level": "manage"}, who=self.session(owner))["token"]
            self.secrets.add(p["token"])
        return self.projects[key]

    def attach(self, project, service):
        if service not in project.setdefault("services", []):
            self.ok("POST", f"/admin/project/{project['id']}/external-service/{service}")
            project["services"].append(service)

    def net(self, name, cidr=None):
        """A network by its name here: the letter of its project, a number, and "x" at the second location."""
        if name not in self.nets:
            site, project = self.sites[name.endswith("x")], self.project(name[0].upper())
            self.attach(project, site["service"])
            row = until(lambda: self.created(project, site, "NETWORK", {"name": f"{self.run}-{name}", **({"cidr": cidr} if cidr else {})}), 300, f"network {name} is made")
            self.nets[name] = {"name": name, "id": row["id"], "vnet": row["externalId"], "cidr": row["data"]["network"]["cidr"], "project": project, "site": site}
        return self.nets[name]

    def created(self, project, site, kind, data):
        got = self.call("POST", f"/project/{project['id']}/cloud", {"type": kind, "data": data}, who=project["token"], service=site["service"])
        if got.status == 409:  # another network change, or a range that is not free yet
            return None
        if got.status not in (200, 202):
            raise Unrun(f"create {kind}: {got.status} {got.text[:300]}")
        return got.data

    def resource(self, project, row_id, method="GET", suffix="", body=None):
        return self.call(method, f"/project/{project['id']}/cloud/{row_id}{suffix}", body, who=project["token"])

    def subnet(self, net, action, cidr=None):
        """ADD_SUBNET or REMOVE_SUBNET, and with it the SDN apply that any change of a customer starts. A new subnet has no
        outbound NAT: Proxmox would leave its rule behind, and the clean-up script would rightly end connections for it."""
        def change():
            got = self.resource(net["project"], net["id"], "POST", "/action", {"action": action, "data": {"cidr": cidr} if cidr else {"snat": False}})
            return None if got.status == 409 and "peering" not in got.text else got  # the location is busy
        return until(change, 300, f"{action} at {net['name']}")

    def cidrs(self, net):
        got = self.resource(net["project"], net["id"])
        if got.status != 200:
            raise Unrun(f"network {net['name']} could not be read: {got.status}")
        return sorted(got.data["data"]["network"]["subnets"])

    def touch(self, net):
        """A customer's network change that leaves the network as it was."""
        before = self.cidrs(net)
        need(self.subnet(net, "ADD_SUBNET").status == 200, f"{net['name']} takes a subnet")
        for cidr in set(self.cidrs(net)) - set(before):
            need(self.subnet(net, "REMOVE_SUBNET", cidr).status == 200, f"{net['name']} gives the subnet back")

    def drop_net(self, name):
        net = self.nets[name]
        until(lambda: self.resource(net["project"], net["id"], "DELETE").status in (200, 202, 204, 404), 300, f"network {name} is deleted")
        del self.nets[name]

    def vm(self, name):
        """The server in the network of that name, with its listener up."""
        if name not in self.servers:
            net, unit = self.net(name), "[Unit]\nAfter=network-online.target\n[Service]\nExecStart=/usr/bin/python3 %s serve\nRestart=always\n[Install]\nWantedBy=multi-user.target\n" % GUEST
            user_data = "#cloud-config\n" + json.dumps({
                "write_files": [{"path": GUEST, "content": (HERE / "guest.py").read_text()}, {"path": "/etc/systemd/system/peerdrill.service", "content": unit}],
                "runcmd": [["systemctl", "daemon-reload"], ["systemctl", "enable", "--now", "peerdrill"]]})
            data = {"name": f"{self.run}-{name}", "flavorId": net["site"]["flavor"], "imageId": net["site"]["image"], "networkIds": [net["id"]],
                    "userData": user_data, "spreadGroup": "drill"}
            row = need(self.created(net["project"], net["site"], "SERVER", data), f"server {name} is taken")

            def built():
                now = self.ok("GET", f"/project/{net['project']['id']}/cloud/{row['id']}", who=net["project"]["token"])
                need(now["data"]["server"]["status"] != "ERROR", f"server {name} is built")
                return now if now["data"]["server"]["status"] == "ACTIVE" else None
            now = until(built, 1200, f"server {name} is active")
            vm = {"net": net, "row": row["id"], "vmid": now["externalId"], "node": now["data"]["server"]["host"]}
            vm["addr"] = until(lambda: self.guest(vm, "addr", net["cidr"])["addr"], 600, f"the tool of server {name} answers")
            until(lambda: self.guest(vm, "tcp", "127.0.0.1", PORT)["ok"], 120, f"the listener of server {name} answers")
            self.servers[name] = vm
        return self.servers[name]

    def guest(self, vm, *args, timeout=60):
        vm = vm if isinstance(vm, dict) else self.vm(vm)
        command = shlex.join(["qm", "guest", "exec", str(vm["vmid"]), "--timeout", str(timeout), "--", "python3", GUEST, *map(str, args)])
        try:
            done = json.loads(self.ssh(vm["net"]["site"], vm["node"], command, timeout=timeout + 30))
            if done.get("exitcode") != 0:
                raise Unrun(f"the probe {args} ended with {done.get('exitcode')}: {done.get('err-data', '')[-200:]}")
            return json.loads(done["out-data"])
        except (ValueError, KeyError):
            raise Unrun(f"the probe {args} gave no answer") from None

    # --- probes ---

    def at(self, target):
        return self.vm(target)["addr"] if re.fullmatch(r"[a-z]\d+x?", target) else target

    def reaches(self, x, y, port=PORT):
        got = self.guest(x, "tcp", self.at(y), port)
        return got if got["ok"] and (port != PORT or self.guest(x, "ping", self.at(y))["ok"]) else None

    def opens(self, x, y, port=PORT, wait=90):
        return until(lambda: self.reaches(x, y, port), wait, f"{x} reaches {y} port {port}")

    def shut(self, x, y, port=PORT):
        for _ in range(3):
            need(not self.guest(x, "tcp", self.at(y), port)["ok"], f"{x} must not reach {y} port {port}")
            need(port != PORT or not self.guest(x, "ping", self.at(y))["ok"], f"{x} must not ping {y}")

    def closes(self, x, y, port=PORT, wait=150):
        """Shut after a change that takes a moment: until one probe fails, and then for good."""
        until(lambda: not self.guest(x, "tcp", self.at(y), port)["ok"], wait, f"{x} no longer reaches {y} port {port}", every=1)
        self.shut(x, y, port)

    def stream(self, name, x, y):
        need(self.guest(x, "stream", name, self.at(y))["ok"], f"a stream from {x} to {y} opens")

    def age(self, name, x):
        return self.guest(x, "age", name)["age"]

    def rules(self, site):
        return self.pve(site, "/cluster/firewall/rules")

    def side(self, site, text):
        """The networks of a rule's source or destination, with those of a set."""
        out = []
        for part in (text or "0.0.0.0/0").split(","):
            if part.startswith("+"):
                entries = self.pve(site, "/cluster/firewall/ipset/" + part[1:].removeprefix("dc/"))
                out += [ipaddress.ip_network(e["cidr"]) for e in entries if ":" not in e["cidr"] and not e.get("nomatch")]
            else:
                out += networks(part)
        return out

    def joins(self, site, a, b):
        """The enabled FORWARD ACCEPTs of the cluster that join a range of a with one of b."""
        a, b, found = networks(",".join(a)), networks(",".join(b)), []
        for r in self.rules(site):
            if r.get("enable") and r["type"] == "forward" and r["action"] == "ACCEPT":
                source, dest = self.side(site, r.get("source")), self.side(site, r.get("dest"))
                if overlaps(source, a) and overlaps(dest, b) or overlaps(source, b) and overlaps(dest, a):
                    found.append(r)
        return found

    def cleanup_pass(self, site, node, fail=False):
        """One run of the node's clean-up script with a conntrack in front of the real one that notes each call and, with
        fail, refuses to end a connection between networks. Returns the script's code and all calls that end connections."""
        refuse = 'case "$1 $*" in -D*--orig-dst*) echo refused >&2; exit 1;; esac' if fail else ""
        # Not in /run, where nothing may be executed. The first call proves that the script will find this conntrack.
        done = self.ssh(site, node, f"""d=$(mktemp -d /var/tmp/peerdrill.XXXXXX); real=$(command -v conntrack) || exit 99
printf '%s\\n' '#!/bin/sh' "echo \\"\\$*\\" >> $d/log" {shlex.quote(refuse)} "exec $real \\"\\$@\\"" > $d/conntrack
chmod 755 $d/conntrack; export PATH=$d:$PATH; conntrack -V >/dev/null; grep -q -e -V $d/log || {{ rm -rf "$d"; exit 98; }}
python3 {SCRIPT} {shlex.quote(self.pool(site))} >/dev/null 2>&1; echo "code $?"; cat $d/log; rm -rf "$d" """)
        first, *calls = done.splitlines()
        if first in ("code 2", "code 127"):
            raise Unrun(f"the clean-up script is not on {node}")
        return int(first.split()[1]), [c for c in calls if c.startswith("-D ")]

    @contextlib.contextmanager
    def capture(self, site, node, flt):
        """What the node sees on every interface while the block runs. lines are filled at its end."""
        d, seen = self.folder(site, node), {"lines": [], "marks": ""}
        stop = f"p=$(cat {d}/pid) && grep -qaF {d}/ /proc/$p/cmdline && kill $p; sleep 1"  # this one and no other
        try:
            self.ssh(site, node, f"setsid tcpdump -Z root -i any -U -w {d}/pcap {shlex.quote(flt)} </dev/null >/dev/null 2>&1 & echo $! > {d}/pid; sleep 2; test -e {d}/pcap")
            yield seen
            self.ssh(site, node, stop)
            seen["lines"] = self.ssh(site, node, f"tcpdump -nn -r {d}/pcap 2>/dev/null").splitlines()
            seen["marks"] = self.ssh(site, node, f"tcpdump -nn -A -r {d}/pcap 2>/dev/null | awk '/ (In|Out|P|M|B) +IP/ {{i=$2}} /peerdrill-clear-text/ {{n[i]++}} END {{for (i in n) print i, n[i]}}'")
        finally:
            self.ssh(site, node, f"{{ {stop}; }} 2>/dev/null; rm -rf {d}", check=False)

    def folder(self, site, node):
        """A new folder on a node, for one use."""
        d = self.ssh(site, node, "command -v tcpdump >/dev/null && mktemp -d /var/tmp/peerdrill.XXXXXX").strip()
        if not re.fullmatch(r"/var/tmp/peerdrill\.\w+", d):
            raise Unrun(f"{node} made no folder")
        return d

    @contextlib.contextmanager
    def restored(self, what, undo):
        """Runs undo behind the block, whatever happened in it. One that fails is tried again at the clean-up."""
        self.owed[what] = undo
        try:
            yield
        finally:
            undo()
            del self.owed[what]

    @contextlib.contextmanager
    def sync_held(self):
        """Keeps the timed syncs of every replica and version waiting: it takes the locks of their jobs in the database,
        as another replica would. At the end of the block they must have been held all the time."""
        mine = f"doc->>'lockedBy' = '{self.run}'"
        take = f"""INSERT INTO "shedLock" (id, doc) SELECT name, jsonb_build_object('lockUntil', clock_timestamp() + interval '6 hours', 'lockedAt', clock_timestamp(), 'lockedBy', '{self.run}')
FROM (VALUES {", ".join(f"('{job}')" for job in SYNC_JOBS)}) AS job(name)
ON CONFLICT (id) DO UPDATE SET doc = EXCLUDED.doc WHERE ("shedLock".doc->>'lockUntil')::timestamptz <= clock_timestamp();\n"""

        def held():
            # Nobody takes a lock before its time is over, so one that is held at the end was held from the start.
            return f"held={len(SYNC_JOBS)}." in self.hook("sql", stdin=f"""SELECT 'held=' || count(*) || '.' FROM "shedLock" WHERE {mine} AND (doc->>'lockUntil')::timestamptz > clock_timestamp();\n""")

        def release():
            self.hook("sql", stdin=f"""UPDATE "shedLock" SET doc = jsonb_set(doc, '{{lockUntil}}', to_jsonb(clock_timestamp())) WHERE {mine};\n""")
        with self.restored("the locks of the sync jobs", release):
            until(lambda: self.hook("sql", stdin=take) is not None and held(), 900, "the sync jobs wait", every=1)
            yield
            if not held():
                raise Unrun("the sync jobs were not held all the time")

    def outward(self, site, lines):
        """The captured packets that left by the uplink."""
        return [line for line in lines if (w := line.split()) and len(w) > 2 and w[1] in site["uplink"] and w[2] == "Out"]

    # --- peerings ---

    def peerings(self, net, who=None, replica=0):
        p = net["project"]
        return self.call("GET", f"/project/{p['id']}/network-peerings?networkId={net['id']}", who=who or p["token"], replica=replica)

    def row(self, x, y, replica=0, who=None):
        """The peering of two networks as x sees it, or None."""
        got = self.peerings(x, who=who, replica=replica)
        if got.status == 404:
            return None
        if got.status != 200:
            raise Unrun(f"the peerings could not be read: {got.status}")
        return next((i for i in got.data["items"] if i["peer"]["networkId"] == y["id"]), None)

    def ask(self, x, y, who=None):
        def asked():
            got = self.call("POST", f"/project/{x['project']['id']}/network-peerings",
                            {"networkId": x["id"], "peerProjectId": y["project"]["id"], "peerNetworkId": y["id"]}, who=who or x["project"]["token"])
            busy = got.status == 409 and ("still being closed" in got.text or "being applied" in got.text or "waiting for an apply" in got.text)
            return None if busy else got
        return until(asked, 480, f"{x['name']} can ask {y['name']}")

    def consent(self, here, peer):
        return {"localNetworkId": here["id"], "localCidrs": self.cidrs(here), "peerNetworkId": peer["id"], "peerCidrs": self.cidrs(peer)}

    def accept(self, row_id, here, peer, replica=0, body=None, who=None):
        p = here["project"]
        return self.call("POST", f"/project/{p['id']}/network-peerings/{row_id}/accept", body or self.consent(here, peer), who=who or p["token"], replica=replica)

    def status(self, x, y, want, wait=240, replica=0):
        return until(lambda: (r := self.row(x, y, replica)) and r["status"] == want and r, wait, f"{x['name']} and {y['name']} are {want}")

    def link(self, x, y):
        """Connects two networks, also when they are or one side has asked already."""
        x, y = self.net(x), self.net(y)
        got = self.ask(x, y)
        need(got.status in (200, 202), f"{x['name']} asks {y['name']}: {got.status} {got.text[:200]}")
        if got.data["status"] == "waiting":
            here, peer = (x, y) if got.data["direction"] == "incoming" else (y, x)
            done = self.accept(got.data["id"], here, peer)
            need(done.status == 200, f"{here['name']} accepts: {done.status} {done.text[:200]}")
        return self.status(x, y, "connected")["id"]

    def end(self, x, y, wait=True, replica=0):
        """Ends a peering. With wait also until no rule joins the two, at each of their locations."""
        x, y = self.net(x), self.net(y)
        row = self.row(x, y)
        if row:
            got = self.call("DELETE", f"/project/{x['project']['id']}/network-peerings/{row['id']}", who=x["project"]["token"], replica=replica)
            need(got.status in (202, 204), f"{x['name']} ends the peering: {got.status} {got.text[:200]}")
        if wait:
            for site in (x["site"], y["site"]):
                until(lambda: not self.joins(site, [x["cidr"]], [y["cidr"]]), 180, f"no rule joins {x['name']} and {y['name']}", every=1)

    def gone(self, x, y, wait=420):
        until(lambda: self.row(self.net(x), self.net(y)) is None, wait, f"the peering of {x} and {y} has no row")

    def remember(self, site):
        """Notes the switch of a location before the first change that can turn it."""
        if site["service"] not in self.was:
            self.was[site["service"]] = self.view(site)["enabled"]

    def peering(self, site, method="GET", suffix="", body=None):
        if method == "PUT":
            self.remember(site)
        return self.call(method, f"/admin/service/{site['service']}/peering{suffix}", body)

    def view(self, site):
        return self.ok("GET", f"/admin/service/{site['service']}/peering")

    def switch(self, site, on=True):
        self.remember(site)
        until(lambda: self.ok("PUT", f"/admin/service/{site['service']}/peering", {"enabled": on}), 180, f"{site['service']} switches peering")

    def drain(self, sites, scope="all", wait=420):
        for site in sites:
            self.remember(site)
            if scope == "all" or self.view(site)["tunnelConnections"]:
                self.alone([site])  # a drain ends everybody's connections
            self.ok("POST", f"/admin/service/{site['service']}/peering/drain", {"scope": scope})
        for site in sites:
            def drained():
                now = self.view(site)
                return now["drained"] if scope == "all" else now["tunnelConnections"] == 0
            until(drained, wait, f"{site['service']} is drained")

    def end_own(self, site=None):
        """Ends the connections of the drill's projects, and no other: all, or those between this location and another one."""
        for p in list(self.projects.values()):
            if "token" not in p or self.deleted(p):
                continue
            base = f"/project/{p['id']}/network-peerings"
            got = self.call("GET", base, who=p["token"])
            if got.status == 404:  # switched off, and nothing is left
                continue
            need(got.status == 200, f"the connections of project {p['key']} can be read: {got.status}")
            for i in got.data["items"]:
                if i["status"] == "removing" or site and (i.get("sameLocation", True) or site["service"] not in (i["local"]["serviceId"], i["peer"]["serviceId"])):
                    continue
                ended = self.call("DELETE", f"{base}/{i['id']}", who=p["token"])
                need(ended.status in (202, 204, 404), f"a connection of project {p['key']} ends: {ended.status} {ended.text[:200]}")

    # --- security groups and Kubernetes ---

    def group(self, project, site, name="default"):
        rows = self.ok("POST", f"/project/{project['id']}/resource?type=SECURITY_GROUP", who=project["token"])
        row = next((r for r in rows if r["serviceId"] == site["service"] and r["data"]["securityGroup"]["name"] == name), None)
        if not row:
            raise Unrun(f"no security group {name} in project {project['key']}")
        return row

    def group_rule(self, group, project, action, **data):
        got = self.resource(project, group["id"], "POST", "/action", {"action": action, "data": data})
        if got.status != 200:
            raise Unrun(f"{action}: {got.status} {got.text[:200]}")

    def allow(self, name, peer, group="default"):
        """Lets a network's servers take connections from a peer's range, once."""
        net, peer = self.net(name), self.net(peer)
        if (net["project"]["id"], net["site"]["service"], group, peer["id"]) not in self.allowed:
            self.group_rule(self.group(net["project"], net["site"], group), net["project"], "ADD_RULE", direction="ingress", remoteIpPrefix=peer["cidr"])
            self.allowed.add((net["project"]["id"], net["site"]["service"], group, peer["id"]))

    def forbid(self, name, peer, group="default"):
        """Takes the rule of allow away again."""
        net, peer = self.net(name), self.net(peer)
        key = (net["project"]["id"], net["site"]["service"], group, peer["id"])
        if key in self.allowed:
            row = self.group(net["project"], net["site"], group)
            rule = next(r for r in row["data"]["securityGroup"]["security_group_rules"] if r["remote_ip_prefix"] == peer["cidr"])
            self.group_rule(row, net["project"], "DELETE_RULE", ruleId=rule["id"])
            self.allowed.discard(key)

    def kubectl(self, *args, stdin=None, check=True):
        try:
            done = subprocess.run(["kubectl", "--kubeconfig", self.kube["config"], *args], input=stdin, capture_output=True, text=True, timeout=300)
        except (OSError, subprocess.TimeoutExpired) as e:
            raise Unrun(f"kubectl: {type(e).__name__}") from None
        if check and done.returncode:
            raise Unrun(f"kubectl {args[0]}: {done.stderr.strip()[-200:]}")
        return done.stdout if check else done

    def cluster(self):
        """A Kubernetes cluster of project A in network a8, with a service on a node port."""
        if not self.kube:
            want = self.config.get("kubernetes")
            if not want:
                raise Unrun("the config has no kubernetes")
            net = self.net("a8")
            p = net["project"]
            self.attach(p, want["service"])
            row = need(self.created(p, {"service": want["service"]}, "KUBERNETES_CLUSTER", {
                "name": self.run, "version": want["version"], "ha": False, "networkId": net["vnet"],
                "nodeGroups": [{"name": "workers", "flavorId": want["flavor"], "count": 1, "rootVolumeGiB": 30}]}), "a cluster is taken")
            self.scratch = self.scratch or tempfile.TemporaryDirectory(prefix=PREFIX)
            path = os.path.join(self.scratch.name, "kubeconfig")

            def config():
                got = self.resource(p, row["id"], "POST", "/action", {"action": "GET_KUBECONFIG", "data": {}})
                if got.status != 200:
                    return False
                with open(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600), "w") as f:
                    f.write(got.data["result"]["kubeconfig"])
                return True
            until(config, 1800, "the cluster has a kubeconfig", every=15)
            self.kube = {"config": path, "group": "k8s-" + row["externalId"]}
            try:
                labels, image = {"app": "peerdrill"}, want.get("image", "registry.k8s.io/e2e-test-images/agnhost:2.53")
                pod = {"containers": [{"name": "web", "image": image, "args": ["netexec", "--http-port=8080"]}]}
                objects = [{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": {"name": "peerdrill"}, "spec": {
                                "selector": {"matchLabels": labels}, "template": {"metadata": {"labels": labels}, "spec": pod}}},
                           {"apiVersion": "v1", "kind": "Service", "metadata": {"name": "peerdrill"}, "spec": {
                               "type": "NodePort", "selector": labels, "ports": [{"port": 80, "targetPort": 8080, "nodePort": NODE_PORT}]}}]
                until(lambda: self.kubectl("apply", "-f", "-", stdin=json.dumps({"apiVersion": "v1", "kind": "List", "items": objects})), 600, "the cluster takes objects", every=10)
                until(lambda: self.kubectl("rollout", "status", "deployment/peerdrill", "--timeout=60s"), 1800, "the pod runs", every=10)
                self.kube["node"] = self.kubectl("get", "nodes", "-o", "jsonpath={.items[0].status.addresses[?(@.type=='InternalIP')].address}")
                self.kube["pod"] = self.kubectl("get", "pods", "-l", "app=peerdrill", "-o", "jsonpath={.items[0].status.podIP}")
            except BaseException:
                self.kube = None  # half a cluster is none for the next point
                raise
        return self.kube

    def pod_reaches(self, host, port):
        """Whether the cluster's pod gets a connection. Its own node port is the control that the probe works."""
        connect = ("exec", "deployment/peerdrill", "--", "/agnhost", "connect", "--timeout=3s")
        self.kubectl(*connect, f"{self.kube['node']}:{NODE_PORT}")
        got = self.kubectl(*connect, f"{host}:{port}", check=False)
        if got.returncode and not re.search(r"^(TIMEOUT|REFUSED)\b", got.stderr, re.M):  # what agnhost says of a closed door
            raise Unrun(f"the probe of the pod did not run: {got.stderr.strip()[-200:]}")
        return got.returncode == 0

    # --- the tunnel ---

    def gateway(self, site):
        return site["gateway"]["node"]

    def set_gateway(self, site, port=None):
        g = site["gateway"]
        fresh = site not in self.gateways_made
        if fresh:
            if self.view(site)["gateway"]:  # the same values again would end its draining, and others could replace it
                raise Unrun(f"{site['service']} has a gateway that the drill did not set")
            self.gateways_made.append(site)  # first: the portal can have saved it although no good answer comes
        got = self.peering(site, "PUT", body={"gateway": {"node": g["node"], "address": g["address"], "port": port or g.get("port", 51820)}})
        if fresh and got.status != 200 and not self.view(site)["gateway"]:
            self.gateways_made.remove(site)
        return got

    def remains(self, site):
        """What a location has of a tunnel, beside its firewall rules. What cannot be read is an error and not nothing."""
        found = ["the fabric pcwan" for running in ([], ["--running", "1"]) if any(f["id"] == "pcwan" for f in self.pve(site, "/cluster/sdn/fabrics/fabric", *running))]
        routes = "".join(f"ip -4 route show table all exact {shlex.quote(self.pool(other))}; " for other in self.sites if other is not site)
        return "; ".join(found + self.ssh(site, self.gateway(site), "set -e; find /etc -xdev '(' -name 'proxcloud-peering.service*' -o -path '/etc/proxcloud/peering.nft*' ')'; "
                                          "if systemctl is-active -q proxcloud-peering.service; then echo the unit proxcloud-peering.service runs; fi; "
                                          "t=$(nft list tables); l=$(ip -o link show); "
                                          "echo \"$t\" | grep proxcloud_peering || true; echo \"$l\" | grep ' pcwan:' || true; " + routes).splitlines())

    def carries(self, site, other):
        """Whether the gateway node sends the other location's range into the tunnel."""
        pool = self.pool(other)
        return all(pool in self.ssh(site, self.gateway(site), look).split() for look in (f"ip -4 route show table all exact {shlex.quote(pool)} dev pcwan", "wg show pcwan allowed-ips"))

    def command(self, site):
        """Gets the gateway command and runs it as root on the node. Returns whether every location was in it."""
        if site["service"] not in self.commanded:
            found = "the gateway" if site not in self.gateways_made else self.remains(site)
            if found:
                raise Unrun(f"{site['service']} has something of a tunnel that the drill did not make: {found[:200]}")
            self.commanded.add(site["service"])
        got = self.ok("POST", f"/admin/service/{site['service']}/peering/command")
        self.ssh(site, self.gateway(site), "bash -s", stdin=got["script"], timeout=600)
        return got["complete"]

    def commands(self, sites):
        """The command at each location, until each has the keys of all others."""
        for _ in range(3):
            if all([self.command(site) for site in sites]):
                return
        raise Failed("the command is complete after three rounds")

    def apply(self, site):
        until(lambda: self.peering(site, "POST", "/apply").status == 200, 300, f"{site['service']} applies its tunnel")

    def peer(self, site, other):
        return next(p for p in self.view(site)["peers"] if p["serviceId"] == other["service"])

    def tunnel_is(self, want, since=0, wait=420, pair=None):
        """Waits for a state of the tunnel, with a handshake after since (seconds since 1970)."""
        here, there = pair or self.sites[:2]

        def look():
            p = self.peer(here, there)
            at = datetime.datetime.fromisoformat(p["handshakeAt"]).timestamp() if p.get("handshakeAt") else 0
            return p["state"] == want and at >= since
        until(look, wait, f"the tunnel is {want}", every=5)

    def tunnel(self):
        """The tunnel between the first two locations, set up as the operator does when it is not there."""
        sites = self.sites[:2]
        for site in sites:
            v = self.view(site)
            if not v["enabled"]:
                self.switch(site)
            if not v["gateway"]:
                got = self.set_gateway(site)
                need(got.status == 200, f"{site['service']} takes the gateway: {got.status} {got.text[:200]}")
        if self.peer(*sites)["state"] != "connected":
            self.commands(sites)
            for site in sites:
                self.apply(site)
            self.tunnel_is("connected")

    def fabric(self, site):
        """The peers of pcwan, {name: ranges} of the saved and of the running configuration."""
        out = {}
        for running in ([], ["--running", "1"]):
            if any(f["id"] == "pcwan" for f in self.pve(site, "/cluster/sdn/fabrics/fabric", *running)):
                for n in self.pve(site, "/cluster/sdn/fabrics/node/pcwan", *running):
                    if n.get("role") == "external":
                        out.setdefault(n["node_id"], set()).update(n.get("allowed_ips") or [])
        return out

    def guarded(self, site):
        """Each peer that is saved or runs has both DROPs for its range."""
        drops = {(r.get("source", ""), r.get("dest", "")) for r in self.rules(site) if r.get("enable") and r["type"] == "forward" and r["action"] == "DROP"}
        for name, ranges in self.fabric(site).items():
            for cidr in ranges:
                need({(cidr, ""), ("", cidr)} <= drops, f"peer {name} at {site['service']} has both DROPs")

    def remove_tunnel(self, site, after=lambda: None):
        """Takes the drill's tunnel of a location away in the documented order, and calls after behind each step."""
        node, base = self.gateway(site), "/cluster/sdn/fabrics"
        if site not in self.gateways_made:
            raise Unrun(f"the gateway of {site['service']} is not the drill's")
        commanded = site["service"] in self.commanded
        self.end_own(site)
        until(lambda: self.view(site)["tunnelConnections"] == 0, 420, f"no connection uses the tunnel of {site['service']}")
        if now := self.view(site)["gateway"]:
            need((now["node"], now["address"]) == (node, site["gateway"]["address"]), f"the gateway of {site['service']} is still the one that the drill set")
            self.drain([site], "locations")
            after()
        if commanded and any(f["id"] == "pcwan" for f in self.pve(site, base + "/fabric")):
            nodes = self.pve(site, base + "/node/pcwan")
            for n in nodes:
                if n.get("role") == "internal" and n.get("peers"):
                    given = [w for i in n["interfaces"] for w in ("--interfaces", ",".join(p for p in i.split(",") if not p.startswith("public_key=")))]
                    self.ssh(site, node, shlex.join(["pvesh", "set", f"{base}/node/pcwan/{n['node_id']}", "--protocol", "wireguard", *given, "--delete", "peers"]))
                    after()
            for n in sorted(nodes, key=lambda n: n.get("role") == "internal"):  # the gateway last
                self.ssh(site, node, f"pvesh delete {base}/node/pcwan/{shlex.quote(n['node_id'])}")
                after()
            self.ssh(site, node, f"pvesh delete {base}/fabric/pcwan")
            after()
        if commanded and any(f["id"] == "pcwan" for f in self.pve(site, base + "/fabric", "--running", "1")):
            self.apply(site)
            after()
        until(lambda: self.peering(site, "PUT", body={"gateway": None}).status == 200, 180, f"{site['service']} gives its gateway up")
        after()
        if commanded:
            # Each step may find its part gone by an earlier try. What counts is the look behind them.
            self.ssh(site, node, "systemctl disable --now proxcloud-peering.service 2>/dev/null; rm -f /etc/systemd/system/proxcloud-peering.service* /etc/proxcloud/peering.nft*; "
                                 "systemctl daemon-reload; nft delete table inet proxcloud_peering 2>/dev/null; true")
            left = self.remains(site)
            need(not left, f"nothing of the tunnel is left at {site['service']}: {left[:300]}")
        self.commanded.discard(site["service"])
        self.gateways_made.remove(site)

    def boot_id(self, site, node):
        return self.ssh(site, node, "cat /proc/sys/kernel/random/boot_id", timeout=20).strip()

    def reboot(self, site, node):
        """Restarts a node, with the drill's servers on it."""
        before = self.boot_id(site, node)
        with contextlib.suppress(Unrun):  # the connection ends with the node
            self.ssh(site, node, "systemctl reboot", timeout=30)
        until(lambda: self.boot_id(site, node) != before, 900, f"{node} is back", every=5)
        self.start_servers(site, [node])

    def start_servers(self, site, nodes):
        """Starts the drill's servers on nodes that were off: a customer's server does not start with its node."""
        for name, vm in self.servers.items():
            if vm["net"]["site"] is site and (node := vm["node"]) in nodes:
                until(lambda: "running" in self.ssh(site, node, f"qm status {vm['vmid']} | grep -q running || qm start {vm['vmid']}; qm status {vm['vmid']}"), 300, f"server {name} runs")
                until(lambda: self.guest(vm, "tcp", "127.0.0.1", PORT)["ok"], 300, f"the listener of server {name} answers")

    # --- start and end ---

    def refuse_foreign(self, sites):
        """Names what the providers have that is not this run's, by the IDs of its projects: another run can have the same
        prefix. A connection needs a project at its provider, so without projects of others each one is this run's."""
        found, own = [], {p["id"] for p in self.projects.values()}
        for site in sites:
            v = self.view(site)
            others = [p for p in self.ok("GET", "/admin/project/external-services/" + site["service"]) if p["id"] not in own and p.get("status") != "DELETED"]
            if v["livePeerings"] and (others or not own):
                found.append(f"{site['service']} has {v['livePeerings']} live peerings")
            if v["gateway"] and site not in self.gateways_made:
                found.append(f"{site['service']} has a gateway")
            if others:
                found.append(f"{site['service']} has {len(others)} projects that are not this run's")
        return found

    def alone(self, sites):
        """For what disturbs or drains a whole provider: nobody else may be there, also with --lab."""
        if self.asked:
            self.adopt()  # a project whose request had no answer is this run's too
        if found := self.refuse_foreign(sites):
            raise Unrun("this needs the providers for itself: " + "; ".join(found))

    def adopt(self):
        """Takes up the projects that were made although no answer came. Returns their names. The list is that of the whole
        portal, so a name alone proves nothing: it has to be the only new project of that name in the organization."""
        rows, taken, unclear = self.ok("GET", "/admin/project"), [], []
        for name, (organization, before) in list(self.asked.items()):
            found = [r["id"] for r in rows if r.get("name") == name and r.get("organizationId") == organization and r["id"] not in before and r.get("status") != "DELETED"]
            if len(found) == 1:
                self.projects[found[0]] = {"id": found[0], "key": name}
                del self.asked[name]
                taken.append(name)
            elif found:
                unclear.append(f"{name} ({', '.join(found)})")
        if unclear:
            raise Unrun("more than one project fits, so none of them is touched: " + "; ".join(unclear))
        return taken

    def switch_back(self, service, was):
        """The switch as it was. Off is refused while a connection is live, so it ends nobody else's."""
        def same():
            at = f"/admin/service/{service}/peering"
            return self.ok("GET", at)["enabled"] == was or self.call("PUT", at, {"enabled": was}).status == 200
        until(same, 420, "it is as it was")

    def clean(self):
        """Removes what this run made, and only that. Returns what is left."""
        left = []

        def step(what, work):
            try:
                work()
            except Exception as e:  # the next steps still have to run
                left.append(f"{what}: {e}")
        for what, undo in reversed(list(self.owed.items())):
            step(what, undo)
        if self.asked:
            step("projects whose request had no answer", self.adopt)
        step("the connections", self.end_own)
        for site in list(self.gateways_made):
            step(f"the tunnel of {site['service']}", lambda: self.remove_tunnel(site))
        for service, was in self.was.items():
            step(f"the switch of {service}", lambda: self.switch_back(service, was))
        for key, p in self.projects.items():
            def delete():
                if self.deleted(p):
                    return
                now = self.ok("GET", "/admin/project/" + p["id"])
                need(now["name"].startswith(self.run), "it has another name")
                self.ok("DELETE", f"/admin/project/{p['id']}/now")
            step(f"project {key}", delete)
        for key, p in self.projects.items():
            step(f"project {key}", lambda: until(lambda: self.deleted(p), 2700, "it is deleted", every=15))
        if self.asked:  # a request without an answer can have gone on after the first look
            step("projects whose request had no answer", lambda: need(not (late := self.adopt()), f"made late: {late}"))
        if self.scratch:
            self.scratch.cleanup()
        return left

    def deleted(self, project):
        got = self.call("GET", "/admin/project/" + project["id"])
        return got.status == 404 or got.status == 200 and got.data.get("status") == "DELETED"


def together(*work):
    """Runs all at the same moment and returns their answers in order."""
    with concurrent.futures.ThreadPoolExecutor(len(work)) as pool:
        return [f.result() for f in [pool.submit(w) for w in work]]
