#!/usr/bin/env python3
"""The files for the operator's monitoring (docs/monitoring.md): the scrape job, the alerts and the dashboard.

promtool of a pinned Prometheus reads each file, then plays every alert against made-up series: it fires, stays quiet just
below, clears, and the other alerts stay quiet all the while. That the names exist in the API is TestMonitoringFiles of
test/integration. Needs Docker; standard library only.
"""
import json
from pathlib import Path
import re
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
FILES = ROOT / "deploy/monitoring"
ALERTS = ROOT / "deploy/charts/proxcloud/files/monitoring/alerts.yaml"
# The image the drill starts too.
IMAGE = re.search(r'PROMETHEUS = "([^"]+@sha256:[0-9a-f]{64})"', (ROOT / "test/observability-drill/drill.py").read_text())[1]

STEPS = 180  # of 30 seconds
ON, UNIT = 'job="proxcloud-api",site="a",instance="%d"', 'unit="minute"'
TASK, DUE = 'task="minutelyCharge"', 'kind="pve.server.create/v1"'
CLOCK, UNPROVED = "proxcloud_provider_metering_clock_timestamp_seconds", "proxcloud_provider_unproved_oldest_timestamp_seconds"
LAST, FAILED = "proxcloud_scheduled_task_last_run_timestamp_seconds", "proxcloud_charge_dispatch_failures_total"
REQUESTS, POOL = "proxcloud_http_requests_total", "proxcloud_db_pool_connections"


def series(name, replica, labels=""):
    return f"{name}{{{ON % replica}{',' if labels else ''}{labels}}}"


def healthy():
    """Two replicas of a site that works. The value of a clock at each step is its time; replica 1 does the charges."""
    out = {}
    for n in (1, 2):
        for name, labels, values in (
                ("up", "", "1x180"), ("proxcloud_build_info", 'version="v1"', "1x180"), ("process_start_time_seconds", "", "0x180"),
                (REQUESTS, 'status="2xx",via="http"', "0+57x180"), (REQUESTS, 'status="5xx",via="http"', "0+1x180"),
                ("proxcloud_db_up", "", "1x180"), (POOL, 'state="used"', "9x180"), (POOL, 'state="max"', "10x180"),
                (CLOCK, 'provider_id="p"', "0+30x180"), (LAST, TASK, "0+30x180" if n == 1 else "0x180"), (FAILED, UNIT, "0x180"),
                ("proxcloud_billing_jobs_dead", "", "0x180"), ("proxcloud_durable_job_oldest_due_seconds", DUE, "0x180")):
            out[series(name, n, labels)] = values
    return out


def both(name, labels, values):
    return {series(name, n, labels): values for n in (1, 2)}


def until(step, then=""):
    """A clock that moves until this step and stands afterwards, or goes on as `then` says."""
    return f"0+30x{step} " + (then or f"{30 * step}x{STEPS - step - 1}")


# An alert as "name severity other=label", at the minutes that are asked about. Everything else has to be quiet then.
ABSENT, ERRORS, DOWN = "ProxCloudAbsent critical site=a", "ProxCloudHighErrorRate warning site=a", "ProxCloudDatabaseDown critical site=a"
STALE, STOPPED = "ProxCloudMeteringStale warning provider_id=p site=a", "ProxCloudMeteringStale critical provider_id=p site=a"
CHARGE, DEAD = "ProxCloudChargeNotRunning critical site=a", "ProxCloudBillingJobsDead critical site=a"
LOCKED = "ProxCloudServerLocked warning provider_id=p site=a"
WAITING = "ProxCloudJobsWaiting warning kind=pve.server.create/v1 site=a"
GONE = None
SCENARIOS = {
    "healthy": ({}, {1: [], 30: [], 89: []}),
    "no replica answers": ({**both("up", "", "0x180"), **both("proxcloud_build_info", 'version="v1"', "_x40 1x139")},
                           {4: [], 6: [ABSENT], 21: []}),
    "one replica does not answer": ({series("up", 2): "0x180", series("proxcloud_build_info", 2, 'version="v1"'): GONE}, {60: []}),
    "no target": (dict.fromkeys(healthy(), GONE), {4: [], 6: ["ProxCloudAbsent critical job=proxcloud-api"]}),
    "another site does not answer": ({'up{job="proxcloud-api",site="b",instance="3"}': "0x180"}, {6: ["ProxCloudAbsent critical site=b"]}),
    "errors just at the limit": (both(REQUESTS, 'status="5xx",via="http"', "0+3x180"), {60: []}),
    "errors": (both(REQUESTS, 'status="5xx",via="http"', "0+4x60 240x119"), {9: [], 12: [ERRORS], 29: [ERRORS], 36: []}),
    "errors of one replica": ({series(REQUESTS, 2, 'status="5xx",via="http"'): "0+10x180"}, {12: [ERRORS]}),
    "errors without traffic": ({**both(REQUESTS, 'status="2xx",via="http"', "0x180"), **both(REQUESTS, 'status="5xx",via="http"', "0+14x180")}, {60: []}),
    "no database": (both("proxcloud_db_up", "", "0x40 1x139"), {1: [], 3: [DOWN], 21: []}),
    "no database for one replica": ({series("proxcloud_db_up", 2): "0x180"}, {60: []}),
    "no reading of the database": (both("proxcloud_db_up", "", GONE), {60: []}),
    "pool of one replica": ({series(POOL, 2, 'state="used"'): "10x40 9x139"},
                            {9: [], 11: ["ProxCloudDatabasePoolFull warning instance=2 job=proxcloud-api site=a"], 21: []}),
    # Stands from minute 10: 15 minutes old at 25, 25 at 35. The sample that proves it at minute 45 clears both.
    "metering": (both(CLOCK, 'provider_id="p"', until(20, "600x69 2700+30x89")), {24: [], 26: [], 28: [STALE], 34: [STALE], 38: [STALE, STOPPED], 46: []}),
    "metering seen by one replica": ({series(CLOCK, 2, 'provider_id="p"'): until(20)}, {60: []}),
    "one project": (both(UNPROVED, 'provider_id="p"', "_x20 600x69 stale"), {26: [], 28: [STALE], 38: [STALE, STOPPED], 46: []}),
    "one project for a short time": (both(UNPROVED, 'provider_id="p"', "_x20 600x28 stale"), {24: [], 28: []}),
    "a lock that was left": (both("proxcloud_provider_left_locks", 'provider_id="p"', "_x20 1x40 stale"), {9: [], 11: [], 13: [LOCKED], 29: [LOCKED], 37: []}),
    "scheduler off": ({**both(CLOCK, 'provider_id="p"', GONE), **both(LAST, TASK, GONE)}, {14: [], 60: []}),
    "charge": ({series(LAST, 1, TASK): until(40, "1200x49 2700+30x89")}, {29: [], 31: [], 33: [CHARGE], 46: []}),
    # Replica 1 did every charge and starts again at minute 20; replica 2 never had one and takes over at minute 27.
    "charge after a restart": ({series(LAST, 1, TASK): until(40, "0x139"), series("process_start_time_seconds", 1): "0x40 1200x139",
                                series(LAST, 2, TASK): "0x54 1620+30x125"}, {21: [], 24: [], 27: [], 60: []}),
    "charge after both start again": ({**both(LAST, TASK, until(40, "0x139")), **both("process_start_time_seconds", "", "0x40 1200x139")},
                                      {23: [], 30: [], 33: [CHARGE]}),
    # Starts at minute 30, so that its first 0 is as old as the clock of the world.
    "new site": ({**both(LAST, TASK, "_x60 0x119"), **both("process_start_time_seconds", "", "_x60 1800x119")}, {31: [], 35: [], 40: [], 43: [CHARGE]}),
    "new site with a late first charge": ({**both(LAST, TASK, "_x60 0x21 2460+30x97"), **both("process_start_time_seconds", "", "_x60 1800x119")},
                                          {40: [], 42: [], 44: [], 60: []}),
    "four failed charges": (both(FAILED, UNIT, "0x40 2x139"), {21: [], 24: [], 29: []}),
    "six failed charges": (both(FAILED, UNIT, "0x40 1 2 3x137"), {21: [], 25: [CHARGE], 33: []}),
    "dead charge": (both("proxcloud_billing_jobs_dead", "", "0x20 1x20 0x138"), {14: [], 16: [DEAD], 22: []}),
    "waiting job": (both("proxcloud_durable_job_oldest_due_seconds", DUE, "0+30x80 0x99"), {16: [], 19: [], 21: [WAITING], 42: []}),
    "waiting job just at the limit": (both("proxcloud_durable_job_oldest_due_seconds", DUE, "900x180"), {60: []}),
}


def scenario(name, changes, asked):
    given = {k: v for k, v in {**healthy(), **changes}.items() if v is not GONE}
    tests = []
    for minute, alerts in asked.items():
        samples = []
        for alert in alerts:
            alertname, severity, *labels = alert.split(" ")
            labels = [f'alertname="{alertname}"', f'severity="{severity}"', *(re.sub("=(.*)", r'="\1"', label) for label in labels)]
            samples.append({"labels": "{%s}" % ",".join(labels), "value": 1})
        tests.append({"expr": 'sum without (alertstate) (ALERTS{alertstate="firing"})', "eval_time": f"{minute}m", "exp_samples": samples})
    return {"name": name, "interval": "30s", "input_series": [{"series": k, "values": v} for k, v in given.items()], "promql_expr_test": tests}


def promtool(files, *args):
    """Runs promtool with these files (name: text) in its own folder, without a network."""
    with tempfile.TemporaryDirectory() as folder:
        for name, text in files.items():
            (Path(folder) / name).write_text(text)
        Path(folder).chmod(0o755)
        return subprocess.run(["docker", "run", "--rm", "--network", "none", "--entrypoint", "sh", "-v", f"{folder}:/w:ro", IMAGE, "-c",
                               "cp -r /w /tmp/w && cd /tmp/w && " + " && ".join(args)], capture_output=True, text=True, timeout=300)


class MonitoringFiles(unittest.TestCase):
    def passes(self, files, *args):
        result = promtool(files, *args)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        return result

    def test_scrape_job_and_its_kubernetes_variant(self):
        text = (FILES / "scrape.yaml").read_text()
        static, commented = text[text.index("    static_configs:"):text.index("\n# In Kubernetes")], re.findall(r"(?m)^#( {4}.*)$", text)
        found = text.replace(static, "\n".join(commented) + "\n")
        self.assertIn("\n    kubernetes_sd_configs:", found)
        secrets = "mkdir -p /etc/prometheus/proxcloud; echo t > /etc/prometheus/proxcloud/token; echo c > /etc/prometheus/proxcloud/ca.pem"
        self.passes({"scrape.yaml": text, "found.yaml": found}, f"({secrets})", "promtool check config scrape.yaml", "promtool check config found.yaml")
        for line in ("job_name: proxcloud-api", "scrape_interval: 30s", "sample_limit: 20000", "credentials_file:", "ca_file:", "server_name:"):
            self.assertIn(line, text)
        self.assertNotIn("insecure_skip_verify", text)

    def test_alerts(self):
        text = ALERTS.read_text()
        for word in ("severity", "summary", "runbook"):
            self.assertEqual(len(re.findall(rf"\b{word}: ", text)), text.count("- alert:"), word)
        self.assertNotIn("http://", text + "https://".join(text.split("https://")[1:]))
        alerts = set(re.findall(r"- alert: (\w+)", text))
        self.assertEqual(alerts, {a.split(" ")[0] for _, asked in SCENARIOS.values() for firing in asked.values() for a in firing})
        tests = {"rule_files": ["alerts.yaml"], "evaluation_interval": "30s", "tests": [scenario(name, *s) for name, s in SCENARIOS.items()]}
        self.passes({"alerts.yaml": text, "tests.yaml": json.dumps(tests)}, "promtool check rules --lint=all --lint-fatal alerts.yaml", "promtool test rules tests.yaml")
        guide = (ROOT / "docs/monitoring.md").read_text()
        for alert in alerts:
            self.assertIn(f"### {alert}\n", guide)

    def test_dashboard(self):
        text = (FILES / "dashboard.json").read_text()
        board = json.loads(text)
        panels = board["panels"]
        self.assertEqual(len({p["id"] for p in panels}), len(panels))
        self.assertEqual([v["name"] for v in board["templating"]["list"]], ["datasource", "site"])
        self.assertEqual(set(re.findall(r'"uid": "([^"]*)"', text)), {"${datasource}", "proxcloud-operator"})
        # One site at a time: the newest charge of one must not hide that another has stopped.
        site = board["templating"]["list"][1]
        self.assertEqual((site["includeAll"], site["multi"]), (False, False))
        rules = []
        for panel in panels:
            if panel["type"] == "row":
                continue
            with self.subTest(panel=panel["title"]):
                self.assertEqual(panel["fieldConfig"]["defaults"]["noValue"], "not reported")
                for target in panel["targets"]:
                    expr = target["expr"]
                    # Every series is asked for with the site, or two portals would be added up.
                    self.assertEqual(expr.count('site="$site"}'), expr.count("{"), expr)
                    rules.append({"record": f"panel{panel['id']}:{target['refId']}", "expr": expr.replace("$site", "a").replace("$__rate_interval", "5m")})
        self.passes({"panels.yaml": json.dumps({"groups": [{"name": "panels", "rules": rules}]})}, "promtool check rules panels.yaml")

    def test_dashboard_keeps_sites_apart(self):
        """Site a made its last charge 20 minutes ago, site b just now, site c starts; one without the label is the empty site."""
        given, jobs = {}, 'kind="k",state="pending"'
        for site, charge, waiting in (("a", until(80, "2400x99"), 3), ("b", "0+30x180", 7), ("c", "0x180", 0), ("", "0+30x180", 5)):
            for name, labels, values in ((LAST, TASK, charge), ("proxcloud_durable_jobs", jobs, f"{waiting}x180")):
                given["%s{%s}" % (name, labels + (f',site="{site}"' if site else ""))] = values
        exprs = {p["title"]: p["targets"][0]["expr"] for p in json.loads((FILES / "dashboard.json").read_text())["panels"] if p["type"] != "row"}
        tests = []
        for site, age, waiting in (("a", 1200, 3), ("b", 0, 7), ("c", None, 0), ("", 0, 5)):
            for title, labels, value in (("Since the last charge", "{}", age), ("Since the last run", f"{{{TASK}}}", age), ("Durable jobs", f"{{{jobs}}}", waiting)):
                tests.append({"expr": exprs[title].replace("$site", site), "eval_time": "60m",
                              "exp_samples": [] if value is None else [{"labels": labels, "value": value}]})
        self.passes({"tests.yaml": json.dumps({"tests": [{"interval": "30s", "input_series": [{"series": k, "values": v} for k, v in given.items()],
                                                          "promql_expr_test": tests}]})}, "promtool test rules tests.yaml")

    def test_dashboard_survives_a_provider_rename(self):
        info = "proxcloud_provider_info"
        given = {
            series(info, 1, 'provider_id="p",name="old",region="r"'): "1",
            series(info, 2, 'provider_id="p",name="new",region="r"'): "1",
            series(info, 2, 'provider_id="q",name="other",region="r"'): "1",
            series(CLOCK, 1, 'provider_id="p"'): "10",
            series(CLOCK, 2, 'provider_id="p"'): "20",
            series(UNPROVED, 2, 'provider_id="p"'): "5",
        }
        panels = {p["title"]: p for p in json.loads((FILES / "dashboard.json").read_text())["panels"]}
        tests = []
        for title, samples in (("Age of the metering clock", {"p": 10, "q": -1}), ("Projects that could not be proved", {"p": 25})):
            expr = panels[title]["targets"][0]["expr"].replace("$site", "a")
            tests.append({"expr": expr, "eval_time": "30s", "exp_samples": [
                {"labels": f'{{provider_id="{provider}",site="a"}}', "value": value} for provider, value in samples.items()
            ]})
        self.passes({"tests.yaml": json.dumps({"tests": [{"interval": "30s", "input_series": [{"series": k, "values": v} for k, v in given.items()],
                                                          "promql_expr_test": tests}]})}, "promtool test rules tests.yaml")


if __name__ == "__main__":
    unittest.main()
