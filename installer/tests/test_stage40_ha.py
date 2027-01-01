#!/usr/bin/env python3
"""Stage 40 unit/render checks. No cluster. Helm tests need the locally cached pinned archives."""
from copy import deepcopy
import importlib.util
import json
from pathlib import Path
import subprocess
import sys
import unittest
from unittest.mock import patch

from ansible.parsing.dataloader import DataLoader
from ansible.plugins.loader import init_plugin_loader
from ansible.template import Templar
import yaml


BOOKS = Path(__file__).resolve().parents[1] / "playbooks"
ROOT = BOOKS.parents[1]
CHART = ROOT / "deploy/charts/proxcloud"
PLAY = yaml.safe_load((BOOKS / "40-mgmt-platform.yml").read_text())[0]
SPEC = importlib.util.spec_from_file_location("check", BOOKS / "tasks/stage40-check.py")
check = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(check)
sys.path.insert(0, str(ROOT / "installer/filter_plugins"))
import portal  # noqa: E402
HTTP2_ENV = [{"name": f"HTTP2_{name}_TIMEOUT_SECONDS", "value": "3"} for name in ("READ_IDLE", "PING")]
OPERATOR_ARGS = ["--leader-lease-duration=6", "--leader-renew-deadline=4"]


def helm(release, chart, values):
    out = subprocess.check_output(["helm", "template", release, str(chart), "-f", "-"],
                                  input=yaml.safe_dump(values), text=True, timeout=60)
    return [d for d in yaml.safe_load_all(out) if d]


def json_patch(obj, changes):
    """The operations of the rollback patch as the API server applies them: all of them or none."""
    obj = deepcopy(obj)
    for op in changes:
        *parents, last = [key.replace("~1", "/").replace("~0", "~") for key in op["path"].split("/")[1:]]
        at = obj
        for key in parents:
            at = at[key]
        if op["op"] == "test":
            if at.get(last) != op["value"]:
                raise ValueError(f"testing path {op['path']}")
        elif op["op"] == "remove":
            del at[last]
        else:
            assert op["op"] == "replace" and last in at, op
            at[last] = op["value"]
    return obj


class Templates(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        init_plugin_loader([])

    def templar(self, mode, **kwargs):
        loader = DataLoader()
        loader.set_basedir(str(BOOKS))
        pc = yaml.safe_load((BOOKS / "group_vars/all/defaults.yml").read_text())["pc_defaults"]
        pc["mode"] = "split"
        pc["services"]["network"]["nodes"] = ["192.0.2.20"]
        pc["mgmt"].update(ha=mode, gateway_vip="192.0.2.90")
        pc["images"]["build"] = False
        variables = {**PLAY["vars"], "pc": pc, "pc_repo_root": str(ROOT), "pc_domain": "example.test",
                     "pc_chart_repo": "example.test/charts", "pc_chart_version": "0.20.0-rc.1", "pc_image_tag": "v0.20.0-rc.1",
                     "pc_image_prefix": "example.test/proxcloud", "pc_url_app": "https://app.example.test",
                     "pc_url_api": "https://api.example.test", "pc_url_admin": "https://admin.example.test",
                     "pc_url_id": "https://id.example.test", "pc_first_mgmt_ip": "192.0.2.10", "pc_gateway_node": "node-a",
                     "pc_ver": {"keycloak": "26.8.4", "cnpg_chart": "0.29.2", "cert_manager_chart": "v1.21.4",
                                "barman_plugin_chart": "0.8.1", "proxcloud": "v0.20.0-rc.1"}, **kwargs}
        return Templar(loader=loader, variables=variables)

    def app(self, mode, **kwargs):
        app = yaml.safe_load(self.templar(mode, **kwargs).template(PLAY["vars"]["app_proxcloud"]))
        source = app["spec"]["source"]["helm"]
        self.assertEqual(set(source), {"releaseName", "valuesObject"})  # compatible with the old broker gate
        return source["valuesObject"]

    def test_modes_and_gateway(self):
        old = self.app(False)
        self.assertEqual(old, self.app("off"))
        self.assertNotIn("haPreview", old)
        self.assertNotIn("replicas", old["api"])
        self.assertNotIn("synchronous", old["cnpg"])
        self.assertNotIn("env", old["cnpg"])
        expand = self.app("database", pc_stage40_expand=True)
        self.assertNotIn("parameters", expand["cnpg"])
        self.assertNotIn("synchronous", expand["cnpg"])
        self.assertNotIn("env", expand["cnpg"])
        db, full = self.app("database"), self.app("on")
        self.assertEqual(full, self.app(True))
        self.assertEqual(db["cnpg"], full["cnpg"])
        self.assertEqual(db["cnpg"]["parameters"], {"max_connections": "300"})
        self.assertEqual(db["cnpg"]["env"], HTTP2_ENV)
        self.assertTrue(full["cnpg"]["synchronous"]["failoverQuorum"])
        for values in (db, expand, full):
            self.assertEqual(values["cnpg"]["instances"], 3)
            for name in ("api", "admin", "ui", "keycloakx"):
                self.assertEqual(values[name]["replicas"], 3 if values is full else 1)
        self.assertEqual(old["api"]["affinity"], db["api"]["affinity"])
        self.assertNotIn("nodeAffinity", full["api"]["affinity"])
        for values, url, san in ((db, "10", "90"), (full, "90", "10")):
            gateway = values["api"]["csiGateway"]
            self.assertEqual(gateway["url"], f"https://192.0.2.{url}:8443")
            self.assertEqual(gateway["extraHosts"], [f"192.0.2.{san}"])
            self.assertEqual(gateway["allowedCIDRs"], ["192.0.2.20/32"])

    def test_operator_chart_matches_installer_budget(self):
        def applications(mode, **kwargs):
            return list(yaml.safe_load_all(self.templar(mode, **kwargs).template(PLAY["vars"]["apps_operators"])))

        off, cert = applications("off")
        operator, same = applications("database")
        self.assertEqual(same, cert)
        self.assertEqual(operator, applications(True)[0])
        self.assertEqual(operator, applications("database", pc_stage40_expand=True)[0])
        self.assertEqual(set(off["spec"]["source"]["helm"]["valuesObject"]), {"config"})
        values = operator["spec"]["source"]["helm"]["valuesObject"]
        self.assertEqual(set(values), {"config", "replicaCount", "affinity", "additionalArgs", "additionalEnv"})
        self.assertEqual(values["config"]["data"]["ENABLE_INSTANCE_MANAGER_INPLACE_UPDATES"], "true")
        self.assertEqual(values["additionalArgs"], OPERATOR_ARGS)
        self.assertEqual(values["additionalEnv"], HTTP2_ENV)
        resources = helm("cnpg", CHART / "charts/cloudnative-pg-0.29.2.tgz", values)
        deploy, = (d for d in resources if d["kind"] == "Deployment")
        container, = deploy["spec"]["template"]["spec"]["containers"]
        for arg in OPERATOR_ARGS:
            self.assertIn(arg, container["args"])
        for env in HTTP2_ENV:
            self.assertIn(env, container["env"])
        tasks = yaml.safe_load((BOOKS / "tasks/stage40-operator.yml").read_text())
        budget = yaml.safe_load(tasks[0]["vars"]["manifest"])
        self.assertEqual(budget["metadata"]["namespace"], operator["spec"]["destination"]["namespace"])
        self.assertEqual(budget["metadata"]["name"], deploy["metadata"]["name"])
        self.assertEqual(budget["spec"], {"selector": deploy["spec"]["selector"], "minAvailable": 1})
        pods = [{"metadata": {"labels": deploy["spec"]["template"]["metadata"]["labels"]}, "spec": {"nodeName": node},
                 "status": {"conditions": [{"type": "Ready", "status": "True"}]}} for node in ("a", "b")]
        deploy["metadata"]["generation"] = budget["metadata"]["generation"] = 1
        deploy["status"] = dict(observedGeneration=1, readyReplicas=2, updatedReplicas=2, availableReplicas=2)
        budget["status"] = dict(observedGeneration=1, currentHealthy=2, expectedPods=2)
        with patch.object(check, "kubectl", side_effect=[deploy, {"items": pods}, budget]):
            check.operator()
        pods[1]["spec"]["nodeName"] = "a"
        with patch.object(check, "kubectl", side_effect=[deploy, {"items": pods}, budget]), self.assertRaises(check.NotReady):
            check.operator()

    def test_installer_values_render_with_pinned_chart(self):
        for mode, count in (("database", 1), ("on", 3)):
            docs = helm("proxcloud", CHART, self.app(mode))
            db, = (d["spec"] for d in docs if d["kind"] == "Cluster")
            self.assertEqual(db["instances"], 3)
            self.assertEqual(db["env"], HTTP2_ENV)
            self.assertTrue(db["postgresql"]["synchronous"]["failoverQuorum"])
            workloads = [d["spec"] for d in docs if d["kind"] in ("Deployment", "StatefulSet")]
            self.assertEqual([w["replicas"] for w in workloads], [count] * 4)
            self.assertEqual(len([d for d in docs if d["kind"] == "PodDisruptionBudget"]), 4 if count == 3 else 0)

    def test_extra_env_refuses_every_variable_the_chart_writes(self):
        pc = self.templar("off").available_variables["pc"]
        pc["jobs"].update(scheduler_enabled=True, maintenance_enabled=False, debug_triggers=True)
        pc["certificates"]["letsencrypt"] = True
        pc["customer_iso"].update(staging_claim="iso-staging", staging_shared=True)
        for mode in ("off", "on"):
            pc["mgmt"]["ha"] = mode
            docs = helm("proxcloud", CHART, self.app(mode, pc=pc))
            api, = (d for d in docs if d["kind"] == "Deployment" and d["metadata"]["name"] == "proxcloud-api")
            names = [e["name"] for e in api["spec"]["template"]["spec"]["containers"][0]["env"]]
            taken = portal._chart_env(pc)
            # The HA pool defaults give way to the same names in extraEnv.
            self.assertEqual([n for n in names if not taken.fullmatch(n)],
                             ["PROXCLOUD_DB_MAX_CONNS", "PROXCLOUD_DB_PEER_TIMEOUT"] if mode == "on" else [])

    def test_backup_in_all_portal_renders(self):
        backup = {"enabled": True, "schedule": "0 0 2 * * *", "s3": {
            "destinationPath": "s3://backups/portal/site", "endpoint": "https://s3.example.test",
            "credsSecret": "portal-writer", "caCertSecret": "portal-s3-ca", "pathStyle": True}}
        for mode, expand in (("off", False), ("database", True), ("database", False), ("on", False)):
            with self.subTest(mode=mode, expand=expand):
                t = self.templar(mode, pc_stage40_expand=expand)
                operators_before = t.template(PLAY["vars"]["apps_operators"])
                app_before = t.template(PLAY["vars"]["app_proxcloud"])
                database = t.available_variables["pc"]["database"]
                del database["backup"]
                self.assertEqual(t.template(PLAY["vars"]["apps_operators"]), operators_before)
                self.assertEqual(t.template(PLAY["vars"]["app_proxcloud"]), app_before)
                self.assertNotIn("\n          backup:", app_before)
                database["backup"] = {"enabled": False}
                self.assertEqual(t.template(PLAY["vars"]["apps_operators"]), operators_before)
                disabled = yaml.safe_load(t.template(PLAY["vars"]["app_proxcloud"]))["spec"]["source"]["helm"]["valuesObject"]
                # Also override hand-set alerts: three-way apply can retain unmanaged fields.
                self.assertEqual(disabled["cnpg"]["backup"], {"enabled": False, "alerts": {"enabled": False}})
                docs = helm("proxcloud", CHART, disabled)
                db, = (d["spec"] for d in docs if d["kind"] == "Cluster")
                self.assertNotIn("plugins", db)
                self.assertFalse({"ObjectStore", "ScheduledBackup"} & {d["kind"] for d in docs})
                database["backup"] = backup
                app_text = t.template(PLAY["vars"]["app_proxcloud"])
                operators = list(yaml.safe_load_all(t.template(PLAY["vars"]["apps_operators"])))
                barman = operators[-1]
                self.assertEqual(barman["metadata"]["name"], "barman-cloud")
                self.assertEqual(barman["spec"]["destination"]["namespace"], "cnpg-system")
                source = barman["spec"]["source"]
                self.assertEqual((source["chart"], source["targetRevision"]), ("plugin-barman-cloud", "0.8.1"))
                self.assertEqual(operators[:-1], list(yaml.safe_load_all(operators_before)))
                tolerations = source["helm"].get("valuesObject", {}).get("tolerations", [])
                self.assertEqual(tolerations, [
                    {"key": "node.kubernetes.io/" + key, "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": 30}
                    for key in ("not-ready", "unreachable")
                ] if mode != "off" else [])
                values = yaml.safe_load(app_text)["spec"]["source"]["helm"]["valuesObject"]
                self.assertEqual(values["cnpg"]["backup"], backup)
                self.assertNotIn("ACCESS_SECRET_KEY", app_text)
                docs = helm("proxcloud", CHART, values)
                store, = (d["spec"] for d in docs if d["kind"] == "ObjectStore")
                db, = (d["spec"] for d in docs if d["kind"] == "Cluster")
                scheduled, = (d["spec"] for d in docs if d["kind"] == "ScheduledBackup")
                self.assertTrue(db["plugins"][0]["isWALArchiver"])
                self.assertEqual(scheduled["schedule"], backup["schedule"])
                self.assertEqual(store["configuration"]["s3Credentials"]["secretAccessKey"],
                                 {"name": "portal-writer", "key": "ACCESS_SECRET_KEY"})
        values["cnpg"]["backup"]["schedule"] = ""
        kinds = {d["kind"] for d in helm("proxcloud", CHART, values)}
        self.assertIn("ObjectStore", kinds)
        self.assertNotIn("ScheduledBackup", kinds)

    def test_backup_gate_and_order(self):
        tasks = {t["name"]: t for t in PLAY["tasks"]}
        guard = tasks["Refuse to drop enabled backups by omission"]
        wait = "Wait for the management Barman Cloud plugin before applying portal backup values"
        names = list(tasks)
        self.assertLess(names.index(guard["name"]), names.index("Install ArgoCD through the k3s helm controller"))
        self.assertLess(names.index("Apply the operator Applications"), names.index(wait))
        self.assertLess(names.index(wait), names.index("Grow the database before requiring synchronous replication"))
        command = tasks[wait]["ansible.builtin.shell"]
        self.assertIn("crd/objectstores.barmancloud.cnpg.io", command)
        self.assertIn("rollout status deploy/barman-cloud-plugin-barman-cloud", command)
        checks = yaml.safe_load((BOOKS / "tasks/portal-backup-check.yml").read_text())
        t = self.templar("off", pc_migration_app={"stdout": json.dumps({"spec": {"source": {"helm": {"valuesObject": {
            "cnpg": {"backup": {"enabled": True}}
        }}}}})})

        def evaluate(expr):
            return t.template("{{ " + expr + " }}")

        self.assertIs(evaluate(guard["when"]), True)
        self.assertIs(evaluate(guard["ansible.builtin.assert"]["that"]), False)
        self.assertIs(evaluate(checks[1]["when"]), True)
        t.available_variables["pc"]["database"]["backup"] = {"enabled": False}
        self.assertIs(evaluate(guard["ansible.builtin.assert"]["that"]), True)
        self.assertIs(evaluate(checks[1]["ansible.builtin.assert"]["that"]), True)
        t.available_variables["pc_chart_version"] = "0.19.1"
        self.assertIs(evaluate(checks[1]["ansible.builtin.assert"]["that"]), False)
        t.available_variables["pc"]["images"]["build"] = True
        self.assertIs(evaluate(checks[1]["ansible.builtin.assert"]["that"]), True)

    def test_backup_values_the_chart_refuses(self):
        checks = yaml.safe_load((BOOKS / "tasks/portal-backup-check.yml").read_text())
        task = next(c for c in checks if c["name"] == "Require backup values that the chart renders")
        pc = self.templar("off").available_variables["pc"]

        def accepts(**backup):
            pc["database"]["backup"] = {"enabled": True, **backup}
            t = self.templar("off", **task["vars"], pc=pc)
            return all(t.template("{{ " + expr + " }}") for expr in task["ansible.builtin.assert"]["that"])

        http = {"endpoint": "http://store.example.test"}
        self.assertTrue(accepts())
        self.assertTrue(accepts(schedule="", retentionDays="14", s3={**http, "allowInsecureEndpoint": True}))
        self.assertTrue(accepts(schedule="0 0 2 * * *", s3={"endpoint": "https://store.example.test", "caCertSecret": "ca"},
                                alerts={"enabled": True}))
        for refused in ({"schedule": "0 2 * * *"}, {"retentionDays": 0}, {"retentionDays": "30d"}, {"retentionDays": 1.5},
                        {"s3": http}, {"s3": {**http, "allowInsecureEndpoint": "true"}}, {"s3": {"caCertSecret": "ca"}},
                        {"schedule": "", "alerts": {"enabled": True}}, {"alerts": {"enabled": "true"}},
                        {"alerts": {"enabled": True, "maxAgeSeconds": 0}}):
            with self.subTest(refused=refused):
                self.assertFalse(accepts(**refused))

    def test_order_and_version_floor(self):
        tasks = PLAY["tasks"]
        names = [t["name"] for t in tasks]
        before, again, after = [i for i, task in enumerate(tasks) if "ansible.builtin.script" in task]
        self.assertLess(before, names.index("Install ArgoCD through the k3s helm controller"))
        self.assertEqual(again + 1, names.index("Apply the ProxCloud Application"))
        self.assertGreater(after, names.index("Wait for the consoles and Keycloak"))
        self.assertEqual(tasks[-1]["ansible.builtin.include_tasks"], "tasks/mgmt-ha-vips.yml")
        templar = self.templar(True)
        version = next(task for task in tasks if task["name"].startswith("Require a published chart"))
        expression = version["ansible.builtin.assert"]["that"][1]
        self.assertIs(templar.template("{{ " + expression + " }}"), True)
        self.assertIs(self.templar(True, pc_ver={"proxcloud": "v0.19.1"}).template("{{ " + expression + " }}"), False)
        self.assertIs(self.templar("off").template("{{ " + tasks[before]["when"] + " }}"), False)
        consoles = tasks[names.index("Wait for the consoles and Keycloak")]["ansible.builtin.shell"]
        for mode in (True, "off"):  # without it only the last rollout of the script counts
            self.assertTrue(self.templar(mode).template(consoles).startswith("set -eu\nk3s kubectl"), mode)

    def test_rollback_paths(self):
        transition = yaml.safe_load((BOOKS / "tasks/stage40-transition.yml").read_text())
        guard = transition[0]
        for old, mode, allowed in (("off", "on", False), ("off", "database", True), ("database", True, True),
                                   ("on", False, False), ("on", "database", True), ("database", "off", True)):
            app = yaml.safe_load(self.templar(old).template(PLAY["vars"]["app_proxcloud"]))
            app["metadata"].update(uid="app-uid", generation=3)
            t = self.templar(mode, pc_migration_app={"stdout": json.dumps(app)}, **guard["vars"])
            with self.subTest(old=old, mode=mode):
                checks = guard["ansible.builtin.assert"]["that"]
                self.assertEqual(all(t.template("{{ " + c + " }}") for c in checks), allowed)
        vip_check = next(task for task in transition if "loop" in task)
        self.assertEqual([item["name"] for item in vip_check["loop"]], ["proxcloud-ha-ingress", "proxcloud-ha-csi-gateway"])
        self.assertIn("get", vip_check["ansible.builtin.command"]["argv"])
        rollback = transition[-1]["block"]
        patch_task, = [task for task in rollback if "ansible.builtin.command" in task and "argv" in task["ansible.builtin.command"]]
        changes = t.template(patch_task["ansible.builtin.command"]["argv"][-1])
        changes = json.loads(changes.removeprefix("--patch="))
        # Argo CD refreshed the Application since it was read: without a status subresource that raises the generation.
        live = deepcopy(app)
        live["metadata"]["generation"] += 1
        live["status"] = {"reconciledAt": "2026-12-31T00:00:00Z"}
        want = deepcopy(live)
        del want["spec"]["source"]["helm"]["valuesObject"]["cnpg"]["synchronous"]
        want["metadata"]["annotations"]["proxcloud.io/database-stage"] = "releasing"
        self.assertEqual(json_patch(live, changes), want)
        for path, value in ((("metadata", "uid"), "other"), (("metadata", "annotations", "proxcloud.io/database-stage"), "on"),
                            (("spec", "source", "helm", "valuesObject", "cnpg", "synchronous", "number"), 2)):
            edited = at = deepcopy(live)
            for key in path[:-1]:
                at = at[key]
            at[path[-1]] = value
            with self.subTest(changed=path), self.assertRaisesRegex(ValueError, "testing path"):
                json_patch(edited, changes)
        final = yaml.safe_load(t.template(PLAY["vars"]["app_proxcloud"]))
        self.assertEqual(final["metadata"]["annotations"]["proxcloud.io/database-stage"], "off")
        db = final["spec"]["source"]["helm"]["valuesObject"]["cnpg"]
        self.assertEqual(db["instances"], 1)
        self.assertEqual(db["parameters"], {"max_connections": "300"})
        self.assertNotIn("synchronous", db)


def snapshot():
    names = [f"proxcloud-pg-{i}" for i in (1, 2, 3)]
    owner = dict(apiVersion=check.CNPG, kind="Cluster", name=check.DB, uid="cluster", controller=True)
    ready = {"type": "Ready", "status": "True"}
    cluster = dict(metadata=dict(namespace="test", name=check.DB, uid="cluster", generation=5),
                   spec=dict(instances=3, primaryUpdateMethod="switchover", postgresql=dict(parameters={"max_connections": "300"},
                             synchronous=dict(method="any", number=1, dataDurability="required", failoverQuorum=True))),
                   status=dict(currentPrimary=names[0], targetPrimary=names[0], currentPrimaryTimestamp="2026-12-30T01:00:00Z",
                               instances=3, readyInstances=3, conditions=[dict(ready, observedGeneration=5)], instancesStatus={"healthy": names}))
    pods = [dict(metadata=dict(name=n, namespace="test", uid=n, ownerReferences=[owner]), spec=dict(nodeName=f"node-{i}"),
                 status=dict(conditions=[ready], podIP=f"192.0.2.{i}")) for i, n in enumerate(names, 1)]
    senders = [dict(name=n, ip=f"192.0.2.{i}", state="streaming", sync="quorum") for i, n in enumerate(names[1:], 2)]
    primary = {"limit": "300", "commit": "on", "sync": 'ANY 1 ("proxcloud-pg-2", "proxcloud-pg-3")',
               "recovery": False, "senders": senders}
    standby = dict(primary, recovery=True, sync="", senders=None)
    quorum = dict(kind="FailoverQuorum", apiVersion=check.CNPG,
                  metadata=dict(name=check.DB, namespace="test", uid="quorum", ownerReferences=[owner]),
                  status=dict(primary=names[0], standbyNames=names[1:], standbyNumber=1, method="any"))
    return [cluster, {"items": pods}, standby, deepcopy(standby), primary, quorum, deepcopy(cluster), {"items": deepcopy(pods)}]


class Evidence(unittest.TestCase):
    def test_live_reads(self):
        with patch.object(check.subprocess, "run", side_effect=[subprocess.CompletedProcess([], 0, json.dumps(x)) for x in snapshot()]) as run:
            check.database("test")
        commands = [call.args[0] for call in run.call_args_list]
        self.assertEqual([args[5] for args in commands if args[4] == "exec"], ["proxcloud-pg-2", "proxcloud-pg-3", "proxcloud-pg-1"])
        self.assertIn("pg_stat_replication", commands[4][-1])
        self.assertIn("failoverquorums.postgresql.cnpg.io", commands[5])
        self.assertTrue(all(args[:4] == ["k3s", "kubectl", "-n", "test"] for args in commands))

    def test_streaming_phase_is_not_ready(self):
        rows = snapshot()
        rows[4].update(limit="100", sync="")
        for replica in rows[4]["senders"]:
            replica["sync"] = "async"
        with patch.object(check, "kubectl", side_effect=rows), self.assertRaises(check.NotReady):
            check.database("test")
        del rows[5]
        with patch.object(check, "kubectl", side_effect=rows):
            check.database("test", "streaming")
        with patch.object(check, "kubectl", side_effect=rows), self.assertRaises(check.NotReady):
            check.database("test", "released")
        rows[4]["limit"] = "300"
        for i in (0, 5):
            del rows[i]["spec"]["postgresql"]["synchronous"]
        with patch.object(check, "kubectl", side_effect=rows):
            check.database("test", "released")
        rows[4]["sync"] = "ANY 1 (*)"
        with patch.object(check, "kubectl", side_effect=rows), self.assertRaises(check.NotReady):
            check.database("test", "released")

    def test_reject_incomplete_or_changing_evidence(self):
        for path, value in (
            ((0, "status", "readyInstances"), 2), ((0, "status", "conditions", 0, "observedGeneration"), 4),
            ((0, "spec", "postgresql", "synchronous", "dataDurability"), "preferred"),
            ((0, "spec", "postgresql", "synchronous", "failoverQuorum"), False),
            ((1, "items", 1, "spec", "nodeName"), "node-1"), ((1, "items", 0, "metadata", "deletionTimestamp"), "now"),
            ((1, "items", 0, "metadata", "ownerReferences", 0, "uid"), "other"),
            ((2, "limit"), "100"), ((3, "recovery"), False), ((4, "commit"), "off"), ((4, "sync"), "ANY 1 (*)"),
            ((4, "senders", 0, "ip"), "192.0.2.4"), ((4, "senders", 1, "state"), "catchup"),
            ((4, "senders", 1, "sync"), "async"), ((5, "status", "standbyNames"), []), ((5, "status", "standbyNumber"), 0),
            ((5, "status", "primary"), "proxcloud-pg-3"), ((5, "metadata", "namespace"), "other"),
            ((6, "status", "currentPrimaryTimestamp"), "changed"), ((7, "items", 1, "metadata", "uid"), "replaced"),
        ):
            rows = snapshot()
            obj = rows
            for key in path[:-1]:
                obj = obj[key]
            obj[path[-1]] = value
            with self.subTest(path=path), patch.object(check, "kubectl", side_effect=rows), self.assertRaises(check.NotReady):
                check.database("test")
        with patch.object(check, "kubectl", side_effect=snapshot()), patch.object(check.time, "monotonic", side_effect=[0, 61]), self.assertRaises(check.NotReady):
            check.database("test")


if __name__ == "__main__":
    unittest.main()
