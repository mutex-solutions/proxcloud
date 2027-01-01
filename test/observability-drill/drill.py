#!/usr/bin/env python3
"""The monitoring drill: proves the operator metrics, the alerts, the traces and the project metrics on a lab (README.md).

Started by run.sh. Every point has its control, says PASS, FAIL or SKIP with the reason, and takes back what it changed.
What only the owner of the lab can do is a command in a variable. No token is ever printed. Standard library only.
"""
import argparse
import json
import os
from pathlib import Path
import re
import secrets
import signal
import ssl
import subprocess
import sys
import time
import urllib.error
import urllib.request

ROOT = Path(__file__).resolve().parents[2]
PROMETHEUS = "prom/prometheus:v3.14.0@sha256:5ce7540c3c00ef4ab0c9d2c995c6a5b9c421f44b4a115d97a2c7af3b1c21cbb0"
COLLECTOR = "otel/opentelemetry-collector:0.167.0@sha256:5aa3a4501ec3748a48ec7bc1558ce8803d8250f3f859cd8fbc789f3f771dac83"
NEEDED = ("DRILL_API_1", "DRILL_API_2", "DRILL_METRICS_1", "DRILL_METRICS_2", "DRILL_METRICS_TOKEN_FILE", "DRILL_OPERATOR_TOKEN_FILE",
          "DRILL_CUSTOMER_A_TOKEN_FILE", "DRILL_CUSTOMER_B_TOKEN_FILE", "DRILL_PROJECT_A", "DRILL_PROJECT_B")
LAST = ("proxcloud_scheduled_task_last_run_timestamp_seconds", "minutelyCharge")
CLOCK = "proxcloud_provider_metering_clock_timestamp_seconds"
TYPES = {"SERVER": "server", "DATABASE_CLUSTER": "database", "KUBERNETES_CLUSTER": "cluster", "LOAD_BALANCER": "loadbalancer"}
STATES = {"ACTIVE": "running", "READY": "running", "SHUTOFF": "stopped", "PAUSED": "stopped", "SUSPENDED": "stopped", "DOWN": "stopped",
          "ERROR": "error", "DEGRADED": "error"}  # metricState of project_metrics.go
MINUTE, HOUR = 60, 3600
CHARGED = 5 * MINUTE + 40  # past the hour: its charge is done, and the charge of the running minute too


class Fail(Exception):
    pass


class Skip(Exception):
    pass


class Stopped(BaseException):
    """A signal. Not an Exception: nothing may take it for the failure of one point."""


def check(ok, text):
    if not ok:
        raise Fail(text)


def parse(text):
    """The samples of a scrape: {name: {(label values in the order of the text): value}}."""
    out = {}
    for name, labels, value in re.findall(r'(?m)^([a-z_:A-Z0-9]+)(?:\{(.*)\})? (\S+)$', text):
        out.setdefault(name, {})[tuple(re.findall(r'[a-zA-Z_]\w*="((?:[^"\\]|\\.)*)"', labels))] = float(value)
    return out


class Drill:
    def __init__(self, env):
        self.env, self.known, self.notes, self.built = env, set(), [], None
        self.undo, self.at_end = [], []  # what to take back after the running point, and after the last one
        missing = [name for name in NEEDED if not env.get(name)]
        if missing:
            raise SystemExit("Set " + ", ".join(missing) + " (README.md says what each is).")
        self.api = [env["DRILL_API_1"].rstrip("/"), env["DRILL_API_2"].rstrip("/")]
        self.metrics = [env["DRILL_METRICS_1"].rstrip("/"), env["DRILL_METRICS_2"].rstrip("/")]
        self.a, self.b = env["DRILL_PROJECT_A"], env["DRILL_PROJECT_B"]
        self.work, self.name = Path(env["DRILL_WORK"]), env["DRILL_NAME"]
        self.prometheus = "http://127.0.0.1:" + env.get("DRILL_PROMETHEUS_PORT", "19090")
        context = ssl.create_default_context(cafile=env.get("DRILL_CA_FILE") or None)
        self.opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect, urllib.request.HTTPSHandler(context=context))

    # ---------------------------------------------------------------- what every point uses
    def say(self, text):
        for secret in self.known:
            text = text.replace(secret, "[secret]")
        print(text, flush=True)

    def token(self, who):
        """Read again for each request: a session ends within minutes, and its owner may write a new one into the file."""
        value = Path(self.env[f"DRILL_{who}_TOKEN_FILE"]).read_text().strip()
        self.known.add(value)
        return value

    def http(self, url, bearer="", method="GET", body=None, headers=None):
        """(status, text). The status is 0 when nothing answers."""
        headers = dict(headers or {})
        if bearer:
            headers["Authorization"] = "Bearer " + bearer
        if body is not None:
            headers["Content-Type"], body = "application/json", json.dumps(body).encode()
        try:
            with self.opener.open(urllib.request.Request(url, body, headers, method=method), timeout=60) as answer:
                return answer.status, answer.read().decode("utf-8", "replace")
        except urllib.error.HTTPError as error:
            with error:
                return error.code, error.read().decode("utf-8", "replace")
        except (OSError, urllib.error.URLError) as error:
            reason = getattr(error, "reason", error)
            if isinstance(reason, ssl.SSLError):
                raise Fail(f"TLS with {url.split('/')[2]}: {reason.__class__.__name__}. Is DRILL_CA_FILE its issuer, and the name in the certificate?")
            return 0, ""

    def call(self, who, method, path, body=None, replica=0, headers=None, ok=(200, 201, 202)):
        """The data of a request that has to work. An answer is never shown: it can hold a token."""
        status, text = self.http(self.api[replica] + "/api/v1" + path, self.token(who), method, body, headers)
        self.worked(status, who, method, path, ok)
        return json.loads(text).get("data") if text.strip() else None

    def worked(self, status, who, method, path, ok=(200, 201, 202)):
        check(status in ok, f"{method} {re.sub('[0-9a-f-]{20,}', '{id}', path)} as {who.lower()} answered {status}" +
              (": write a fresh session into the file of its token" if status == 401 else ""))

    def create(self, what, who, path, body, find, remove, headers=None, entries=None):
        """(status, data, function that takes it back) of a create. How to take it back is registered before the request goes
        out: when its answer is lost, `find` looks for what it made, under the name that only this run knows."""
        made, bearer, entries = [], self.token(who), self.undo if entries is None else entries
        back = self.later(what, lambda: remove(made[0] if made else self.wait(
            "no clear answer came to its create, so look for it again later. Found under its name", 2 * MINUTE, find)), entries)
        status, text = self.http(self.api[0] + "/api/v1" + path, bearer, "POST", body, headers)
        if 400 <= status < 500:
            entries.pop()  # refused: there is nothing to take back
            return status, None, back
        data = json.loads(text)["data"] if status in (200, 201, 202) else None
        if data:
            made.append(data["id"])
        return status, data, back

    def scrape(self, token, project, replica=0):
        return self.http(f"{self.api[replica]}/api/v1/project/{project}/metrics", token)

    def facts(self, replica=0):
        status, text = self.http(self.metrics[replica] + "/metrics", self.token("METRICS"))
        check(status == 200, f"the metrics listener of replica {replica + 1} answered {status}")
        return parse(text)

    def need(self, *names):
        missing = [name for name in names if not self.env.get(name)]
        if missing:
            raise Skip("set " + ", ".join(missing))

    def owner(self, name, *args):
        """A command of the lab's owner. Its output is not shown, because this script cannot know what is in it."""
        done = subprocess.run(["bash", "-c", self.env[name], name, *args], stdin=subprocess.DEVNULL, capture_output=True, timeout=1800)
        check(done.returncode == 0, f"the command in {name} failed with {done.returncode}; run it by hand to see why")

    def sql(self, query):
        done = subprocess.run(["bash", "-c", self.env["DRILL_SQL"]], input=query, capture_output=True, text=True, timeout=120)
        check(done.returncode == 0, f"the command in DRILL_SQL failed with {done.returncode}; run it by hand with SELECT 1")
        return [line.split("\t") for line in done.stdout.splitlines() if line]

    def wait(self, what, seconds, probe, every=5):
        """The first true answer of the probe. An error of the probe counts as no until the time is over."""
        end, last = time.time() + seconds, ""
        while True:
            try:
                found = probe()
                if found:
                    return found
                last = ""
            except Fail as error:
                last = f" ({error})"
            if time.time() >= end:
                raise Fail(f"{what}: not within {seconds // MINUTE or 1} min{last}")
            time.sleep(every)

    def alive(self):
        self.wait("both API replicas answer", 15 * MINUTE,
                  lambda: all(self.http(api + "/api/v1/platform-configuration/default")[0] == 200 for api in self.api))

    def later(self, what, action, entries=None):
        """Has the action run at the end of the point, or earlier when the point calls what it gets back."""
        entry, entries = (what, action), self.undo if entries is None else entries
        entries.append(entry)

        def now():
            if entry in entries:
                action()
                entries.remove(entry)
        return now

    def clean(self, entries):
        """Takes back the newest change first. One that fails is named, and the rest goes on."""
        left = []
        while entries:
            what, action = entries[-1]
            try:
                action()
            except Exception as error:  # noqa: BLE001: whatever it is, the next change is taken back too
                left.append(f"{what}: {error if isinstance(error, Fail) else error.__class__.__name__}")
            entries.pop()  # only now: a signal in the middle leaves it for the last clean
        return left

    def ask_token(self, who="CUSTOMER_A"):
        """(status, token, function that revokes it on replica 1): asks for a token of the level metrics in the customer's project."""
        path, name = f"/project/{self.a if who == 'CUSTOMER_A' else self.b}/access-tokens", "drill-" + secrets.token_hex(5)
        status, made, revoke = self.create(
            "revoke the token " + name, who, path, {"name": name, "level": "metrics"},
            lambda: next((t["id"] for t in self.call(who, "GET", path) or () if t["name"] == name), None),
            lambda token: self.call(who, "DELETE", f"{path}/{token}", ok=(200, 204, 404)))
        if made:
            self.known.add(made["token"])
        return status, made and made["token"], revoke

    def new_token(self, who="CUSTOMER_A"):
        status, token, revoke = self.ask_token(who)
        self.worked(status, who, "POST", "/project/{id}/access-tokens")
        return token, revoke

    def server_request(self):
        """(name, body, headers) of a create of the server in DRILL_SERVER_FILE."""
        body = json.loads(Path(self.env["DRILL_SERVER_FILE"]).read_text())
        name = "drill-" + secrets.token_hex(5)
        body["type"], body["data"] = "SERVER", {**body.get("data", {}), "name": name}
        return name, body, {"Idempotency-Key": name, **{k: self.env[v] for k, v in (("x-service-id", "DRILL_SERVICE_ID"), ("x-region-id", "DRILL_REGION")) if self.env.get(v)}}

    def built_server(self, path):
        """Waits until the server runs."""
        def built():
            now = (self.call("CUSTOMER_A", "GET", path)["data"]["server"] or {}).get("status")
            if now == "ERROR":
                raise Skip("the server of DRILL_SERVER_FILE cannot be built in this lab: its page in the console has the reason until the drill deletes it")
            return now == "ACTIVE"
        self.wait("the server of the drill runs", 20 * MINUTE, built, 10)

    def server(self):
        """The drill's own server in project A, made once and removed after the last point."""
        if self.built:
            return self.built
        name, body, headers = self.server_request()
        path = f"/project/{self.a}/cloud"

        def find():
            row = self.call("CUSTOMER_A", "GET", f"{path}/creates/{name}").get("resourceId")
            return row if row and self.call("CUSTOMER_A", "GET", f"{path}/{row}")["data"]["server"]["name"] == name else None
        # Until the create has ended the delete answers 409.
        status, row, _ = self.create("delete the server " + name, "CUSTOMER_A", path, body, find, lambda row: self.wait(
            "the server of the drill is deleted", 20 * MINUTE,
            lambda: self.call("CUSTOMER_A", "DELETE", f"{path}/{row}", ok=(200, 202, 204, 404)) or True, 10), headers, self.at_end)
        self.worked(status, "CUSTOMER_A", "POST", path)
        self.built_server(f"{path}/{row['id']}")
        self.built = {"id": row["id"], "name": name, "path": f"{path}/{row['id']}"}
        return self.built

    # ---------------------------------------------------------------- Prometheus and the collector
    def files(self):
        """The configuration of both containers: the shipped files with the addresses of this lab in the scrape job."""
        shipped = (ROOT / "deploy/monitoring/scrape.yaml").read_text()
        schemes = {m.split("://")[0] for m in self.metrics}
        check(len(schemes) == 1, "one metrics listener has TLS and the other has not")
        targets = json.dumps([m.split("://")[1] for m in self.metrics])
        text = re.sub(r"targets: \[.*\]", lambda _: "targets: " + targets, shipped)
        check(text != shipped, "the shipped scrape job has another form than this script knows")
        text = text.replace("scheme: https", "scheme: " + schemes.pop())
        # Without a CA Prometheus trusts the public ones, and without a name each target has the one that the drill uses too.
        tls = {"ca_file": "/etc/prometheus/proxcloud/ca.pem"} if self.env.get("DRILL_CA_FILE") else {}
        if self.env.get("DRILL_METRICS_SERVER_NAME"):
            tls["server_name"] = self.env["DRILL_METRICS_SERVER_NAME"]
        text = re.sub(r"    tls_config:\n(      .*\n)+", lambda _: f"    tls_config: {json.dumps(tls)}\n", text)
        secret = self.work / "prometheus/proxcloud"
        secret.mkdir(parents=True)
        for folder in ("data", "traces"):
            (self.work / folder).mkdir()
        (secret / "token").write_text(self.token("METRICS"))
        if self.env.get("DRILL_CA_FILE"):
            (secret / "ca.pem").write_text(Path(self.env["DRILL_CA_FILE"]).read_text())
        (self.work / "prometheus/scrape.yaml").write_text(text)
        (self.work / "prometheus/alerts.yaml").write_text((ROOT / "deploy/charts/proxcloud/files/monitoring/alerts.yaml").read_text())
        (self.work / "prometheus/prometheus.yml").write_text(
            "global: {evaluation_interval: 30s}\nrule_files: [alerts.yaml]\nscrape_config_files: [scrape.yaml]\n")
        (self.work / "collector.yaml").write_text(json.dumps({
            "receivers": {"otlp": {"protocols": {"http": {"endpoint": self.env.get("DRILL_COLLECTOR_ADDRESS", "127.0.0.1:4318")}}}},
            "exporters": {"file": {"path": "/traces/spans.json"}},
            "service": {"telemetry": {"metrics": {"level": "none"}}, "pipelines": {"traces": {"receivers": ["otlp"], "exporters": ["file"]}}}}))

    def docker(self, *args):
        done = subprocess.run(["docker", *args], stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=600)
        check(done.returncode == 0, f"docker {args[0]} failed: {done.stderr.strip()[-300:]}")

    def start(self):
        self.files()
        # run.sh removes what these files name, and nothing else.
        run = lambda name: ["run", "-d", "--cidfile", f"{self.work}/{name}.cid", "--name", f"{self.name}-{name}", "--network", "host",  # noqa: E731
                            "--user", f"{os.getuid()}:{os.getgid()}", "--read-only", "--cap-drop", "ALL"]
        self.docker(*run("prometheus"), "-v", f"{self.work}/prometheus:/etc/prometheus:ro", "-v", f"{self.work}/data:/prometheus",
                    PROMETHEUS, "--config.file=/etc/prometheus/prometheus.yml", "--storage.tsdb.path=/prometheus",
                    "--web.listen-address=" + self.prometheus.split("//")[1])
        self.docker(*run("collector"), "-v", f"{self.work}/collector.yaml:/etc/otelcol/config.yaml:ro",
                    "-v", f"{self.work}/traces:/traces", COLLECTOR)
        self.wait("Prometheus scrapes both replicas", 5 * MINUTE, lambda: self.query('count(up{job="proxcloud-api"} == 1)') == {(): 2.0})
        self.started = time.time()

    def query(self, expr):
        status, text = self.http(self.prometheus + "/api/v1/query?query=" + urllib.request.quote(expr))
        check(status == 200, f"Prometheus answered {status}")
        return {tuple(sorted(s["metric"].items())): float(s["value"][1]) for s in json.loads(text)["data"]["result"]}

    def firing(self, expr='ALERTS{alertstate="firing"}'):
        return {dict(labels)["alertname"] for labels in self.query(f"count by (alertname) ({expr})")}

    def spans(self):
        """Every span that has arrived, with its trace, parent, name and attributes."""
        file, out = self.work / "traces/spans.json", []
        for line in file.read_text().splitlines() if file.exists() else ():
            try:
                batch = json.loads(line)
            except ValueError:
                continue  # the last line while it is written
            out += [s for r in batch.get("resourceSpans", ()) for scope in r.get("scopeSpans", ()) for s in scope.get("spans", ())]
        return out

    # ---------------------------------------------------------------- the points
    def private_listener(self):
        """200 with the bearer on both replicas; without or with a wrong one 401; not on the application port"""
        sizes = []
        for n, url in enumerate(self.metrics):
            start = time.time()
            status, text = self.http(url + "/metrics", self.token("METRICS"))
            took, samples = time.time() - start, len(re.findall(r"(?m)^[^#\n]", text))
            check(status == 200 and "proxcloud_build_info{" in text, f"replica {n + 1} answered {status}, or has no series of the portal")
            check(samples < 20000 and len(text) < 3_000_000 and took < 1, f"the scrape of replica {n + 1} is too big or slow: {samples} samples, {len(text)} bytes, {took:.2f} s")
            sizes.append(f"{samples} samples, {len(text) // 1000} kB, {took:.2f} s")
            for bearer in ("", secrets.token_hex(32)):
                status, text = self.http(url + "/metrics", bearer)
                check(status == 401 and "proxcloud_" not in text, f"replica {n + 1} answered {status} {'to a wrong' if bearer else 'without a'} bearer, not 401")
        for url in (*self.api, *filter(None, [self.env.get("DRILL_MANAGEMENT_1", "").rstrip("/")])):
            check("proxcloud_build_info" not in self.http(url + "/metrics", self.token("METRICS"))[1], "a public or management port serves the operator metrics")
        self.notes += sizes

    def heartbeats(self):
        """The stored metering clock of each provider."""
        return {provider: float(at) for provider, at in self.sql(
            """SELECT id, extract(epoch FROM (doc->>'lastOkAt')::timestamptz)::numeric(20,3) FROM "meterState" WHERE doc->>'lastOkAt' IS NOT NULL""")}

    def facts_move(self):
        """charges, jobs, pool and provider clocks are there and move; the exported clock is the stored heartbeat"""
        self.need("DRILL_SQL")
        before = [self.facts(n) for n in (0, 1)]
        for n, seen in enumerate(before):
            for name in (LAST[0], CLOCK, "proxcloud_provider_info", "proxcloud_db_up", "proxcloud_db_pool_connections", "proxcloud_durable_job_oldest_due_seconds"):
                check(name in seen, f"replica {n + 1} has no {name}")
        newest = lambda seen: max(s[LAST[0]].get((LAST[1],), 0) for s in seen)  # noqa: E731
        stored = {}

        def same():
            for provider, at in self.heartbeats().items():
                stored.setdefault(provider, set()).add(at)
            return all(any(abs(at - s) < 0.01 for s in stored.get(provider, ())) for seen in (self.facts(0), self.facts(1)) for (provider,), at in seen[CLOCK].items())
        self.wait("the exported metering clocks are the stored ones", 3 * MINUTE, same)
        self.wait("the charge of the next minutes shows", 4 * MINUTE, lambda: newest([self.facts(0), self.facts(1)]) > newest(before))
        self.wait("the metering clocks move", 4 * MINUTE, lambda: (now := self.facts()[CLOCK]) and all(now.get(k, 0) > at for k, at in before[0][CLOCK].items()))

    def revocation(self):
        """a token revoked on replica 1 is refused on replica 2 at the next request; a second one still works"""
        (one, revoke), (two, _) = self.new_token(), self.new_token()
        for token in (one, two):
            check(self.scrape(token, self.a, 1)[0] == 200, "replica 2 refuses a new token")
        revoke()
        status = self.scrape(one, self.a, 1)[0]
        check(status == 401, f"replica 2 answered {status} to the revoked token, not 401")
        check(self.scrape(two, self.a, 1)[0] == 200, "the other token does not work any more")

    def customer_scrape(self):
        """states as in the resource list; figures follow the guest; no other project and no other route"""
        token, _ = self.new_token()
        for what, bearer in (("customer B", self.token("CUSTOMER_B")), ("a token of project B", self.new_token("CUSTOMER_B")[0])):
            check(self.scrape(bearer, self.b)[0] == 200, f"{what} cannot read project B, so nothing is proved about project A")
            foreign = self.scrape(bearer, self.a)[0]
            check(foreign == 404, f"{what} reads project A: {foreign}, not 404")
        status = self.http(f"{self.api[0]}/api/v1/project/{self.a}/resources/counts", token)[0]
        check(status == 403, f"a token of the level metrics reads the resource counts: {status}, not 403")

        self.need("DRILL_SERVER_FILE", "DRILL_LOAD")
        server = self.server()

        def samples():
            status, text = self.scrape(token, self.a)
            check(status == 200, f"the scrape answered {status}")
            return parse(text)

        def states(reading):
            return {(labels[1], labels[4]) for labels in reading.get("proxcloud_resource_state", ())}

        def same():
            listed = set()
            for kind, field in TYPES.items():
                group = set()
                for row in self.call("CUSTOMER_A", "POST", f"/project/{self.a}/resource?type={kind}") or ():
                    data = (row.get("data") or {}).get(field) or {}
                    # Left out by the scrape: what is still built, and the machines of a load balancer.
                    if data.get("status") not in (None, "", "BUILD") and not data.get("loadBalancerId"):
                        group.add((row["id"], STATES.get(data["status"], "other")))
                if not group:
                    raise Skip(f"project A has no {kind} resource to compare")
                listed |= group
            return listed == states(samples())
        self.wait("the states are those of the resource list", 3 * MINUTE, same, 15)

        def use(reading):
            return tuple(next((v for labels, v in reading.get("proxcloud_server_" + metric, {}).items() if labels[1] == server["id"]), None)
                         for metric in ("cpu_usage_ratio", "memory_used_bytes", "memory_total_bytes"))

        def measured():
            figures = use(samples())
            return figures if None not in figures else None

        before, _, _ = self.wait("the new server has CPU and memory figures", 5 * MINUTE, measured, 15)
        self.owner("DRILL_LOAD", server["id"], server["name"])
        self.wait("the CPU figure rises above 0.5 under load", 5 * MINUTE, lambda: (use(samples())[0] or 0) > max(0.5, before), 15)
        self.call("CUSTOMER_A", "POST", server["path"] + "/action", {"action": "STOP"})

        def stopped():
            reading = samples()
            return use(reading) == (None, None, None) and (server["id"], "stopped") in states(reading)

        self.wait("the stopped server has no CPU or memory figures and is stopped", 8 * MINUTE, stopped, 15)

    def suspension(self):
        """suspended: the scrape works, a new token is refused; deleted: refused at once, no token or figure left"""
        self.need("DRILL_ORGANIZATION", "DRILL_SQL", "DRILL_SERVER_FILE")
        service = self.env.get("DRILL_SERVICE_ID") or " ".join(labels[0] for labels in self.facts()[CLOCK])
        if " " in service:
            raise Skip("there are several providers: set DRILL_SERVICE_ID")
        other, _ = self.new_token()
        name, organization = "drill-" + secrets.token_hex(5), self.env["DRILL_ORGANIZATION"]
        figures = lambda project: f"SELECT count(*) FROM server_use WHERE project_id='{project}'"  # noqa: E731

        def remove(project):
            # The delete only hands the project to a job, and answers 400 while that job has it. The job removes the project
            # after its last resource. The figures go ten minutes after the last sample, and a failed teardown waits ten too.
            self.call("OPERATOR", "DELETE", f"/admin/project/{project}/now", ok=(200, 202, 400, 404))
            rows = f"""SELECT (SELECT count(*) FROM project WHERE id='{project}')
                + (SELECT count(*) FROM access_tokens WHERE doc->>'projectId'='{project}')
                + (SELECT count(*) FROM service_accounts WHERE doc->>'projectId'='{project}') + ({figures(project)})"""
            self.wait("nothing is left of the deleted project, no resource, token, service account or figure", 30 * MINUTE,
                      lambda: self.sql(rows) == [["0"]], 15)
        # Only ever the project that this drill made. What is made in it below goes with it.
        status, made, delete = self.create(
            "delete the project " + name, "CUSTOMER_A", "/project", {"name": name, "organizationId": organization},
            lambda: next((p["id"] for p in self.call("CUSTOMER_A", "GET", "/project") or () if (p["name"], p["organizationId"]) == (name, organization)), None), remove)
        self.worked(status, "CUSTOMER_A", "POST", "/project")
        project = made["id"]
        path = f"/project/{project}"
        # A server with figures, so that there is something to leave.
        self.call("OPERATOR", "POST", f"/admin{path}/external-service/{service}")
        _, body, headers = self.server_request()
        headers["x-service-id"] = service
        network = self.call("CUSTOMER_A", "POST", path + "/cloud", {"type": "NETWORK", "data": {"name": name}}, headers={**headers, "Idempotency-Key": name})["id"]
        for field in ("networkInterfaces", "securityGroupIds", "securityGroupNames"):  # those of project A
            body["data"].pop(field, None)
        body["data"]["networkIds"] = [network]
        self.built_server(f"{path}/cloud/" + self.call("CUSTOMER_A", "POST", path + "/cloud", body, headers=headers)["id"])
        self.wait("the server in the new project has figures", 5 * MINUTE, lambda: self.sql(figures(project)) == [["1"]], 15)
        account = self.call("CUSTOMER_A", "POST", path + "/service-accounts", {"name": "drill", "level": "read"})["id"]
        tokens = [self.call("CUSTOMER_A", "POST", path + owner + "/access-tokens", {"name": "drill", "level": "metrics"})["token"]
                  for owner in ("", "/service-accounts/" + account)]
        self.known.update(tokens)
        for token in tokens:
            check(self.scrape(token, project)[0] == 200, "a token of the new project does not work")
        self.call("OPERATOR", "POST", f"/admin{path}/DISABLED")
        for token in tokens:
            check(self.scrape(token, project, 1)[0] == 200, "the suspended project cannot be scraped")
        status = self.http(f"{self.api[0]}/api/v1{path}/access-tokens", self.token("CUSTOMER_A"), "POST", {"name": "drill", "level": "metrics"})[0]
        check(400 <= status < 500 and status != 401, f"a new token for the suspended project answered {status}")
        self.call("OPERATOR", "DELETE", f"/admin{path}/now")
        for token in tokens:
            check(self.scrape(token, project, 1)[0] in (401, 404), "the project that is being deleted can still be scraped")
        delete()
        check(self.scrape(other, self.a)[0] == 200, "the other project cannot be scraped any more")

    def traces(self):
        """a create shows its request, its attempt and its Proxmox calls; no foreign trace id, no token, name or id"""
        self.need("DRILL_SERVER_FILE")
        foreign, path = secrets.token_hex(16), f"/project/{self.a}/resources/counts"
        self.call("CUSTOMER_A", "GET", path, headers={"traceparent": f"00-{foreign}-{secrets.token_hex(8)}-01", "baggage": "drill=" + foreign})
        route = "GET /api/v1/project/{id}/resources/counts"
        self.wait("the span of a request arrives (does the API export to DRILL_COLLECTOR_ADDRESS, without sampling?)", MINUTE,
                  lambda: any(s["name"] == route for s in self.spans()))
        check(all(s["traceId"] != foreign for s in self.spans()), "the API took over the trace id of a caller")
        server = self.server()

        def create():
            spans = self.spans()
            roots = {s["traceId"] for s in spans if s["name"] == "server create" and not s.get("parentSpanId")}
            return any(s["name"] == "POST /api/v1/project/{id}/cloud" for s in spans) and any(s["traceId"] in roots and s["name"].startswith("pve ") for s in spans)
        self.wait("the create shows its request, its attempt and its calls to Proxmox", 2 * MINUTE, create)
        text = (self.work / "traces/spans.json").read_text()
        private = {"a token": self.known, "an id": {self.a, self.b, server["id"]}, "a name": {server["name"]}, "a header of a caller": {foreign}}
        for what, values in private.items():
            check(not any(v and v in text for v in values), f"the traces hold {what}")
        collector = (self.work / "collector.cid").read_text()
        self.docker("stop", collector)
        again = self.later("start the collector", lambda: self.docker("start", collector))
        for _ in range(20):
            start = time.time()
            self.call("CUSTOMER_A", "GET", path)
            check(time.time() - start < 5, "the API is slow while the collector is down")
        again()

    def billing(self):
        """a locked table of the figures changes no charge: two full hours, the second with the lock"""
        self.need("DRILL_SQL", "DRILL_LOCK_SAMPLES")
        charges = f"""SELECT b.id||'/'||coalesce(i->>'resourceType','')||'/'||(i->>'resourceId'), coalesce(i->'timeUnits'->>'minute','0'),
            coalesce(i->'timeUnits'->>'hour','0'), coalesce(i->>'netAmount','0') FROM bill b, jsonb_array_elements(b.doc->'items') i
            WHERE b.doc->>'status'='OPEN' AND i->>'projectId' IN ('{self.a}','{self.b}') AND i->>'resourceId' IS NOT NULL"""
        # The session of the lock is known by the name that only this run has; the lock counts in this database alone.
        mark = "drill-" + secrets.token_hex(8)
        locks = """SELECT l.pid FROM pg_locks l WHERE l.locktype='relation' AND l.relation=to_regclass('server_use') AND l.mode='AccessExclusiveLock'
            AND l.granted AND l.database=(SELECT oid FROM pg_database WHERE datname=current_database())"""
        ours = f"FROM pg_stat_activity WHERE application_name='{mark}' AND datname=current_database()"

        def charged(at):
            time.sleep(max(0, at - time.time()))
            return {row[0]: tuple(float(v) for v in row[1:]) for row in self.sql(charges)}
        now = time.time()
        start = now + (CHARGED - now) % HOUR
        first, second, end = charged(start), charged(start + HOUR), start + 2 * HOUR
        check(not self.sql(locks), "somebody else holds a lock on the table of the figures")
        holder = subprocess.Popen(["bash", "-c", self.env["DRILL_LOCK_SAMPLES"], "DRILL_LOCK_SAMPLES", mark], stdin=subprocess.DEVNULL,
                                  stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True)

        def released():
            self.sql(f"SELECT pg_terminate_backend(pid) {ours}")  # a client that is gone does not end its statement
            return not self.sql(locks)

        def release():
            if holder.poll() is None:
                os.killpg(holder.pid, signal.SIGTERM)
                holder.wait(30)
            self.wait("no session has the lock. One without the name that DRILL_LOCK_SAMPLES gets as $1 is not ended here", MINUTE, released)
        unlock = self.later("release the lock on server_use", release)
        held = f"{locks} AND l.pid IN (SELECT pid {ours})"
        pids = self.wait("the command in DRILL_LOCK_SAMPLES holds the lock, in a session with the application name that it gets as $1", MINUTE, lambda: self.sql(held))
        providers, seen = {labels[0] for labels in self.facts()[CLOCK]}, {}

        def sampled():
            """Whether every clock has a sample of the last minute before `end`. Fails after a missed one."""
            stored, now = self.heartbeats(), time.time()
            for provider in providers:
                at = stored.get(provider, 0)
                before, since = seen.get(provider, (at, now))
                # A sample each minute. Half a minute is for its run; after a missed one two minutes lie between them.
                check(at - before < 1.5 * MINUTE and now - since < 1.5 * MINUTE, "the metering missed a minute while the table is locked")
                seen[provider] = (at, now if at != before else since)
            return all(seen[provider][0] >= end - MINUTE for provider in providers)
        while time.time() < end:
            sampled()
            time.sleep(min(15, max(0, end - time.time())))
        third = charged(end)
        # The clock has the time at which a sample began, and is written when it is done: that can be a moment after `end`.
        self.wait("the last sample of the hour with the lock", MINUTE // 2, sampled)
        check(self.sql(held) == pids, "the lock did not last for the hour, so this proves nothing")
        unlock()
        check(first.keys() == second.keys() == third.keys(),
              f"the charges are not the same ones: {len(first)}, {len(second)} and {len(third)} rows after the three hours (did a resource change?)")
        step = lambda old, new: {k: tuple(round(b - a, 9) for a, b in zip(old[k], new[k])) for k in old}  # noqa: E731
        plain, locked = step(first, second), step(second, third)
        check(any(map(any, plain.values())), "nothing was charged in the hour before, so this proves nothing: run a server in project A")
        wrong = [k for k in plain if plain[k] != locked[k]]
        check(not wrong, f"{len(wrong)} of {len(plain)} charges of the hour with the lock differ from the hour before (did a resource change?)")
        self.notes.append(f"{len(plain)} charges compared")

    def alerts(self):
        """all alerts quiet for an hour; the provider blocked: ProxCloudMeteringStale fires; free again: it clears"""
        self.need("DRILL_BLOCK_PROVIDER", "DRILL_UNBLOCK_PROVIDER")
        quiet = int(self.env.get("DRILL_QUIET_MINUTES", "60"))
        time.sleep(max(0, self.started + quiet * MINUTE - time.time()))
        fired = self.firing(f'max_over_time(ALERTS{{alertstate="firing"}}[{quiet}m])')
        check(not fired, f"fired before anything was blocked: {', '.join(sorted(fired))}")
        free = self.later("free the way to Proxmox (DRILL_UNBLOCK_PROVIDER)", lambda: self.owner("DRILL_UNBLOCK_PROVIDER"))
        self.owner("DRILL_BLOCK_PROVIDER")
        start = time.time()
        self.wait("ProxCloudMeteringStale fires", 25 * MINUTE, lambda: "ProxCloudMeteringStale" in self.firing(), 15)
        took = time.time() - start
        free()
        check(took > 10 * MINUTE, "the alert came before the clock can have been 15 minutes old")
        self.wait("ProxCloudMeteringStale clears", 10 * MINUTE, lambda: "ProxCloudMeteringStale" not in self.firing(), 15)
        self.notes.append(f"fired after {took / MINUTE:.0f} min")

    def default_off(self):
        """all switches empty: port closed, scrape 404, level refused, no figures; the same build with them answers"""
        self.need("DRILL_SWITCH_OFF", "DRILL_SWITCH_ON", "DRILL_SQL")
        token, _ = self.new_token()

        def works():
            return all(self.http(m + "/metrics", self.token("METRICS"))[0] == 200 for m in self.metrics) and all(self.scrape(token, self.a, n)[0] == 200 for n in (0, 1))
        check(works(), "the metrics do not answer with the switches set")
        on = self.later("set the switches again (DRILL_SWITCH_ON)", lambda: (self.owner("DRILL_SWITCH_ON"), self.alive()))
        self.owner("DRILL_SWITCH_OFF")
        self.alive()
        for n in (0, 1):
            self.wait(f"the metrics port of replica {n + 1} is closed", 2 * MINUTE, lambda: self.http(self.metrics[n] + "/metrics", self.token("METRICS"))[0] == 0)
            status = self.scrape(token, self.a, n)[0]
            check(status == 404, f"the scrape of a project answered {status}, not 404")
        status = self.ask_token()[0]
        check(status == 403, f"a token of the level metrics answered {status}, not 403")
        if self.sql("SELECT to_regclass('server_use') IS NOT NULL") in ([["t"]], [["true"]]):
            check(self.sql("SELECT count(*) FROM server_use") == [["0"]], "the table of the figures is not empty")
        on()
        self.wait("the metrics answer again", 2 * MINUTE, works, 15)  # a token may scrape ten times a minute

    def back_and_forth(self):
        """an earlier v0.20 build starts on the same database and refuses the token; this build takes it again"""
        self.need("DRILL_OLD_VERSION", "DRILL_NEW_VERSION")
        (token, _), counts = self.new_token(), f"/project/{self.a}/resources/counts"
        check(self.scrape(token, self.a)[0] == 200, "the new token does not work")
        new = self.later("go back to this build (DRILL_NEW_VERSION)", lambda: (self.owner("DRILL_NEW_VERSION"), self.alive()))
        self.owner("DRILL_OLD_VERSION")
        self.alive()
        for n in (0, 1):
            # A route that it has: it knows no scrape, so a 404 there says nothing about the token.
            self.call("CUSTOMER_A", "GET", counts, replica=n)
            status = self.http(f"{self.api[n]}/api/v1{counts}", token)[0]
            check(status == 401, f"the earlier build answered {status} to a token of the level metrics, not 401")
        new()
        for n in (0, 1):
            self.wait("the token works again", 2 * MINUTE, lambda: self.scrape(token, self.a, n)[0] == 200, 10)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None  # a token goes only where the variables say


# In this order: the hours of `billing` are the quiet time of `alerts`, and the points that restart the API come last.
POINTS = {"private-listener": Drill.private_listener, "facts": Drill.facts_move, "revocation": Drill.revocation, "traces": Drill.traces,
          "customer-scrape": Drill.customer_scrape, "suspension": Drill.suspension, "billing": Drill.billing, "alerts": Drill.alerts,
          "default-off": Drill.default_off, "back-and-forth": Drill.back_and_forth}


def run(drill, names):
    """Runs the points and returns the exit code: 1 after a FAIL or when something could not be taken back."""
    failed, left = [], []
    try:
        drill.start()
        for name in names:
            drill.notes = []
            try:
                POINTS[name](drill)
                result = "PASS"
            except Skip as reason:
                result, drill.notes = "SKIP", [str(reason)]
            except Fail as reason:
                result, drill.notes = "FAIL", [str(reason)]
            except Exception as error:  # noqa: BLE001: an answer of another form than expected fails its point alone
                result, drill.notes = "FAIL", [f"unexpected {error.__class__.__name__} in line {last_line(error)}"]
            left += drill.clean(drill.undo)
            if result == "FAIL":
                failed.append(name)
            drill.say(f"{result}  {name}" + (": " + "; ".join(drill.notes) if drill.notes else ""))
    except Fail as reason:
        failed.append("start")
        drill.say(f"FAIL  start: {reason}")
    finally:
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
        left += drill.clean(drill.undo) + drill.clean(drill.at_end)
        for what in left:
            drill.say(f"LEFT  do it by hand: {what}")
    return 1 if failed or left else 0


def last_line(error):
    at = error.__traceback__
    while at.tb_next and at.tb_next.tb_frame.f_code.co_filename == __file__:
        at = at.tb_next
    return at.tb_lineno


def main(argv, env):
    parser = argparse.ArgumentParser(description="The monitoring drill (README.md).")
    parser.add_argument("--list", action="store_true", help="show the points and stop")
    parser.add_argument("--only", default=",".join(POINTS), metavar="POINT[,POINT...]", help="run these points only")
    args = parser.parse_args(argv)
    if args.list:
        for name, point in POINTS.items():
            print(f"{name:17} {point.__doc__}")
        return 0
    names = args.only.split(",")
    if unknown := [n for n in names if n not in POINTS]:
        parser.error(f"no such point: {', '.join(unknown)}")
    drill = Drill(env)

    def stop(*_):
        raise Stopped()
    signal.signal(signal.SIGTERM, stop)
    try:
        return run(drill, [n for n in POINTS if n in names])
    except Stopped:
        print("Stopped. What the drill had changed is taken back, except what is named above.")
        return 130


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:], os.environ))
