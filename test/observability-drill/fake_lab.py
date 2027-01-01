"""A lab for the self-test of the drill: two API replicas, their metrics listeners and a Prometheus, as far as drill.py asks.

Time is the lab's own: a sleep of the drill moves it, and with it the clocks, the charges and the alerts. `fault` breaks
one promise of the product, so that the test sees the point that has to notice it; "lost token" and its like do what was
asked and never answer, and "unheard token" does not even do it. Standard library only.
"""
import http.server
import json
from pathlib import Path
import re
import threading
import time as real

METRICS, OPERATOR, CUSTOMER_A, CUSTOMER_B = ("token-of-" + who for who in ("the-metrics-listener", "the-operator", "customer-a", "customer-b"))
A, B, ORGANIZATION = "a" * 24, "b" * 24, "c" * 24
PROVIDER = "d" * 24
RESOURCES = {"DATABASE_CLUSTER": ("database", "database"), "KUBERNETES_CLUSTER": ("cluster", "cluster"), "LOAD_BALANCER": ("loadbalancer", "load_balancer")}


class Lab:
    def __init__(self, folder, fault=""):
        self.folder, self.fault, self.now = Path(folder), fault, 1_800_000_000.0 - 1_800_000_000 % 3600 + 120
        self.clock = self.charge = self.now
        self.minutes, self.blocked_at, self.fired = 0.0, None, set()
        self.projects, self.tokens, self.servers = {A: "ENABLED", B: "ENABLED"}, {}, {}
        self.names, self.attached, self.networks, self.creates, self.figures = {}, {A, B}, {}, {}, {}
        self.spans, self.count, self.calls, self.revoked = [], 0, [], set()
        self.servers_http = [http.server.ThreadingHTTPServer(("127.0.0.1", 0), type("Handler", (Handler,), {"lab": self, "part": part})) for part in range(5)]
        for server in self.servers_http:
            threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True).start()
        self.urls = [f"http://127.0.0.1:{s.server_address[1]}" for s in self.servers_http]

    def close(self):
        for server in self.servers_http:
            server.shutdown()
            server.server_close()

    def has(self, name):
        return (self.folder / name).exists()

    # The `time` of drill.py.
    def time(self):
        return self.now

    def sleep(self, seconds):
        real.sleep(0.02 if seconds <= 5 else 0)  # a command of the owner runs in real time
        while seconds > 0:
            step = min(30, seconds)
            seconds -= step
            self.now += step
            self.tick(step)

    def tick(self, step):
        if self.has("blocked"):
            self.blocked_at = self.blocked_at or self.now
        elif self.fault != "clock stands":
            beat = 120 if self.fault == "lock slows the clock" and self.has("locked") else 60
            sample = self.now - (self.now - 15) % beat  # the product samples at second 15
            self.blocked_at = None
            if not (self.fault == "last beat is missed" and self.has("locked") and sample % 3600 // 60 == 5):
                self.clock = max(self.clock, sample)
        if not self.has("stalled"):  # the deletion job
            for project in [p for p, status in self.projects.items() if status == "DELETE_IN_PROGRESS"]:
                del self.projects[project]
                self.servers = {k: v for k, v in self.servers.items() if v["project"] != project}
                self.networks = {k: v for k, v in self.networks.items() if v != project}
                if self.fault != "tokens stay":
                    self.tokens = {k: t for k, t in self.tokens.items() if t["project"] != project}
        self.charge = self.now
        self.minutes += step / 60 * (0.5 if self.fault == "lock slows the charge" and self.has("locked") else 1)
        self.figures |= {name: (s["project"], self.now) for name, s in self.servers.items() if s["status"] == "ACTIVE" and self.projects[s["project"]] == "ENABLED"}
        if self.fault != "figures stay":
            self.figures = {name: f for name, f in self.figures.items() if f[1] > self.now - 600}
        stale = self.now - self.clock > 900 + 120 and self.fault != "no alert"
        self.firing = {"ProxCloudMeteringStale"} if stale else set()
        self.fired |= self.firing | ({"ProxCloudJobsWaiting"} if self.fault == "false alarm" else set())

    firing, asked, beats = set(), 0, 0

    def sql(self, query):
        # The file holds the application name of the session with the lock.
        holder = (self.folder / "locked").read_text().strip() if self.has("locked") else None
        ours = holder and f"application_name='{holder}'" in query
        if "pg_terminate_backend" in query:
            if ours:
                (self.folder / "locked").unlink()
            return [["t"]] if ours else []
        if "pg_locks" in query:
            if "application_name" in query:
                self.asked += 1
                if self.fault == "late lock" and self.asked == 1:
                    return []
                # The command of the owner runs in real time. Waiting for it here makes the first question find the lock.
                until = real.time() + 5
                while not self.has("locked") and real.time() < until:
                    real.sleep(0.01)
                holder = (self.folder / "locked").read_text().strip() if self.has("locked") else None
                ours = holder and f"application_name='{holder}'" in query
            return [["4711"]] if ours or holder and "application_name" not in query else []
        if "meterState" in query:
            self.beats += self.has("locked")
            return [[PROVIDER, f"{self.clock:.3f}"]]
        if "FROM bill" in query:
            rows = [[f"bill/SERVER/{n}", str(int(self.minutes)), "0", str(int(self.minutes) * 0.25)] for n in (1, 2)]
            return rows[:1] if self.fault == "lock drops a charge" and self.has("locked") else rows
        if "to_regclass" in query:
            return [["t"]]
        if "FROM server_use" in query:
            project = query.rpartition("project_id='")[2][:24]
            tokens = sum(t["project"] == project for t in self.tokens.values()) if "access_tokens" in query else 0
            tokens += "FROM project " in query and project in self.projects
            return [[str(tokens + sum(f[0] == project for f in self.figures.values()))]]
        raise AssertionError("a query the lab does not know: " + query)

    def docker(self, *args):
        self.calls.append(args)

    def span(self, name, trace, parent=""):
        self.spans.append({"traceId": trace, "name": name, "parentSpanId": parent, "attributes": []})
        file = self.folder / "work/traces/spans.json"
        file.write_text(json.dumps({"resourceSpans": [{"scopeSpans": [{"spans": self.spans}]}]}) + "\n{\"cut")


class Handler(http.server.BaseHTTPRequestHandler):
    lab, part, lost = None, 0, False

    def log_message(self, *args):
        pass

    def answer(self, status, body=None, text=None):
        if self.lost:
            self.close_connection = True
            return self.connection.close()
        raw = (json.dumps({"data": body}) if text is None else text).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json" if text is None or text[:1] == "{" else "text/plain; version=0.0.4")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do(self):
        lab = self.lab
        body = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or "{}")
        bearer = (self.headers.get("Authorization") or "").removeprefix("Bearer ")
        if self.part == 4:
            return self.prometheus()
        if self.part >= 2:
            if lab.has("off") and lab.fault != "port stays open":
                self.close_connection = True
                return self.connection.close()
            if bearer != METRICS and lab.fault != "no bearer needed":
                return self.answer(401, text="")
            return self.answer(200, text=f'''# HELP proxcloud_build_info x
proxcloud_build_info{{version="v1"}} 1
proxcloud_db_up 1
proxcloud_db_pool_connections{{state="used"}} 1
proxcloud_durable_job_oldest_due_seconds{{kind="x"}} 0
proxcloud_provider_info{{name="lab",provider_id="{PROVIDER}",region="r"}} 1
proxcloud_provider_metering_clock_timestamp_seconds{{provider_id="{PROVIDER}"}} {lab.clock:.3f}
proxcloud_scheduled_task_last_run_timestamp_seconds{{task="minutelyCharge"}} {lab.charge if self.part == 2 else 0}
''')
        path = self.path.removeprefix("/api/v1")
        if path == "/platform-configuration/default":
            return self.answer(200, {})
        what = self.command == "POST" and ("token" if path.endswith("/access-tokens") else "project" if path == "/project" else str(body.get("type")).lower())
        self.lost = lab.fault in (f"lost {what}", f"unheard {what}")
        if lab.fault == f"unheard {what}":
            return self.answer(0)
        self.request_span(path)
        return self.api(path, body, bearer)

    do_GET = do_POST = do_DELETE = do

    def request_span(self, path):
        trace = self.headers["traceparent"].split("-")[1] if self.headers.get("traceparent") and self.lab.fault == "takes the trace id" else f"{len(self.lab.spans):032x}"
        route = path if self.lab.fault == "path in a span" else re.sub(r"[0-9a-f]{24}|(srv|drill)-\w+", "{id}", path)
        self.lab.span(f"{self.command} /api/v1{route}", trace)

    def prometheus(self):
        query = self.path.partition("=")[2]
        if "up%7B" in query:
            return self.answer(200, text=json.dumps({"data": {"result": [{"metric": {}, "value": [0, "2"]}]}}))
        names = self.lab.fired if "max_over_time" in query else self.lab.firing
        return self.answer(200, text=json.dumps({"data": {"result": [{"metric": {"alertname": n}, "value": [0, "1"]} for n in names]}}))

    def api(self, path, body, bearer):
        lab, method = self.lab, self.command
        token = lab.tokens.get(bearer)
        if token is None and self.part == 1 and lab.fault == "replica 2 keeps a token":
            token = lab.revoked and {"project": A} or None
        if token is None and bearer not in (OPERATOR, CUSTOMER_A, CUSTOMER_B) or token and lab.has("old") and lab.fault != "old build takes the token":
            return self.answer(401)
        if lab.has("old") and path.endswith("/metrics"):
            return self.answer(404)  # it has no such route
        if path.startswith("/admin/project/"):
            project, action = path.split("/")[3:5]
            if bearer != OPERATOR or project in (A, B):
                return self.answer(403)
            if project not in lab.projects:
                return self.answer(404)
            if method == "DELETE" and action == "now":
                if lab.projects[project] == "DELETE_IN_PROGRESS":
                    return self.answer(400)
                lab.projects[project] = "DELETE_IN_PROGRESS"  # the rest is for the job in tick()
            elif action == "external-service":
                lab.attached.add(project)
            else:
                lab.projects[project] = action
            return self.answer(200, {})
        if path == "/project" and method == "GET":
            return self.answer(200, [{"id": k, "name": v, "organizationId": ORGANIZATION} for k, v in lab.names.items() if k in lab.projects])
        if path == "/project":
            lab.count += 1
            project = f"{lab.count:024x}"
            lab.projects[project], lab.names[project] = "ENABLED", body["name"]
            return self.answer(200, {"id": project})
        project, _, rest = path.removeprefix("/project/").partition("/")
        if token and token["project"] != project and lab.fault != "token reads other projects":
            return self.answer(404)
        if token and rest != "metrics" and lab.fault != "token reads more" and not lab.has("old"):
            return self.answer(403)
        owner = {A: CUSTOMER_A, B: CUSTOMER_B}.get(project, CUSTOMER_A)
        if project not in lab.projects or not token and bearer != owner and lab.fault != "project open to others":
            return self.answer(404)
        if rest == "metrics":
            return self.answer(404) if lab.projects[project] == "DELETE_IN_PROGRESS" else self.metrics(project)
        if rest.endswith("access-tokens") and method == "POST":
            if lab.projects[project] != "ENABLED" or lab.has("off") and lab.fault != "level stays open":
                return self.answer(403)
            lab.count += 1
            secret = f"pct_{lab.count:040x}"
            lab.tokens[secret] = {"project": project, "id": f"{lab.count:064x}", "name": body["name"], "owner": bearer}
            return self.answer(200, {"id": f"{lab.count:064x}", "token": secret})
        if rest == "access-tokens":
            return self.answer(200, [{"id": t["id"], "name": t["name"]} for t in lab.tokens.values() if (t["project"], t["owner"]) == (project, bearer)])
        if "access-tokens/" in rest:
            gone = [k for k, t in lab.tokens.items() if t["id"] == rest.rpartition("/")[2]]
            for k in gone:
                lab.revoked.add(k)
                del lab.tokens[k]
            return self.answer(200 if gone else 404, {})
        if rest == "service-accounts":
            return self.answer(200, {"id": "account"})
        if rest == "resources/counts":
            return self.answer(200, {})
        if rest.startswith("resource?type="):
            kind = rest.partition("=")[2]
            if kind == "SERVER":
                return self.answer(200, [self.row(i) for i, v in lab.servers.items() if v["project"] == project])
            if project == A and kind in RESOURCES and lab.fault != "only servers":
                field, label = RESOURCES[kind]
                return self.answer(200, [{"id": label, "data": {field: {"status": "READY"}}}])
            return self.answer(200, [])
        if rest == "cloud":
            lab.count += 1
            if body["type"] == "NETWORK":
                lab.networks[f"net-{lab.count}"] = project
                return self.answer(200, {"id": f"net-{lab.count}"})
            if project not in lab.attached or project != A and [lab.networks.get(n) for n in body["data"]["networkIds"]] != [project]:
                return self.answer(400)
            new = f"srv-{lab.count}"
            lab.servers[new] = {"name": body["data"]["name"], "status": "BUILD", "since": lab.now, "project": project}
            lab.creates[self.headers["Idempotency-Key"]] = new
            lab.span("server create", "f" * 32)
            lab.span("pve POST", "f" * 32, "1" * 16)
            return self.answer(202, self.row(new))
        if rest.startswith("cloud/creates/"):
            new = lab.creates.get(rest.rpartition("/")[2])
            return self.answer(200, {"state": "DONE", "resourceId": new} if new else {"state": "FREE"})
        name, _, action = rest.removeprefix("cloud/").partition("/")
        if name not in lab.servers or lab.servers[name]["project"] != project:
            return self.answer(404)
        if lab.servers[name]["status"] == "BUILD" and lab.now > lab.servers[name]["since"] + 40:
            lab.servers[name]["status"] = "ERROR" if lab.fault == "no room" else "ACTIVE"
        if method == "DELETE":
            if lab.servers[name]["status"] == "BUILD":
                return self.answer(409)
            del lab.servers[name]
            return self.answer(200, {})
        if action:
            lab.servers[name]["status"] = {"STOP": "SHUTOFF"}[body["action"]]
        return self.answer(200, self.row(name))

    def row(self, name):
        return {"id": name, "type": "SERVER", "data": {"server": {k: self.lab.servers[name][k] for k in ("name", "status")}}}

    def metrics(self, project):
        lab, out = self.lab, "proxcloud_truncated 0\n"
        if lab.has("off"):
            return self.answer(404)
        if project == A and lab.fault != "only servers":
            for _, kind in RESOURCES.values():
                out += f'proxcloud_resource_state{{project_id="{project}",resource_id="{kind}",region="r",type="{kind}",state="running"}} 1\n'
        for name, server in lab.servers.items():
            if server["project"] != project:
                continue
            labels = f'project_id="{project}",resource_id="{name}",region="r"'
            state = "running" if server["status"] == "ACTIVE" or lab.fault == "state stands" else "stopped"
            if server["status"] != "BUILD":
                out += f'proxcloud_resource_state{{{labels},type="server",state="{state}"}} 1\n'
            if server["status"] == "ACTIVE":
                out += f'proxcloud_server_cpu_usage_ratio{{{labels}}} {0.9 if lab.has("load") or lab.fault == "CPU stuck high" else 0.01}\n'
                if lab.fault != "no memory figures":
                    out += f'proxcloud_server_memory_used_bytes{{{labels}}} 536870912\nproxcloud_server_memory_total_bytes{{{labels}}} 1073741824\n'
        return self.answer(200, text=out)
