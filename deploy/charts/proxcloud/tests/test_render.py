"""Run after helm dependency build. Requires PyYAML and Jinja2, no cluster."""
import base64
import copy
import hashlib
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import textwrap
import unittest

import yaml

CHART = Path(__file__).resolve().parents[1]
ROOT = CHART.parents[2]
sys.path.insert(0, str(ROOT / "deploy/tests"))
import test_durable_jobs

SECRETS = ("--set", "api.encryptionKey=validation-only,postgresql.auth.password=validation-only")
BACKUP = ("cnpg.backup.enabled=true,cnpg.backup.s3.destinationPath=s3://cnpg-backups/portal,"
          "cnpg.backup.s3.credsSecret=backup-writer")


def render(*args):
    return subprocess.check_output(["helm", "template", "regression", str(CHART), "-n", "pc-test", *args], timeout=120)


class PortalChart(unittest.TestCase):
    def test_preview(self):
        docs = list(yaml.safe_load_all(render(*SECRETS, "-f", CHART / "values-ha.yaml")))
        self.assertFalse({d["kind"] for d in docs} & {"StatefulSet", "ScheduledBackup", "ObjectStore", "PrometheusRule"})
        cluster, = (d["spec"] for d in docs if d["kind"] == "Cluster")
        self.assertNotIn("plugins", cluster)
        self.assertEqual(cluster["instances"], 3)
        self.assertEqual(cluster["postgresql"], {
            "synchronous": {"method": "any", "number": 1, "dataDurability": "required", "failoverQuorum": True},
            "parameters": {"max_connections": "300"},
        })
        self.assertEqual(cluster["primaryUpdateMethod"], "switchover")
        self.assertEqual(cluster["affinity"], {"enablePodAntiAffinity": True, "podAntiAffinityType": "required",
                                               "topologyKey": "kubernetes.io/hostname"})
        self.assertEqual({e["name"]: e["value"] for e in cluster["env"]},
                         {"HTTP2_READ_IDLE_TIMEOUT_SECONDS": "3", "HTTP2_PING_TIMEOUT_SECONDS": "3"})
        budgets = {d["metadata"]["name"]: d["spec"] for d in docs if d["kind"] == "PodDisruptionBudget"}
        for comp in ("api", "ui", "admin"):
            name = "regression-proxcloud-" + comp
            spec, = (d["spec"] for d in docs if d["kind"] == "Deployment" and d["metadata"]["name"] == name)
            self.assertEqual(spec["replicas"], 3)
            self.assertEqual(budgets[name], {"selector": spec["selector"], "maxUnavailable": 1})
            self.assertEqual(spec["strategy"], {"type": "RollingUpdate", "rollingUpdate": {"maxSurge": 0, "maxUnavailable": 1}})
            self.assertGreater(spec["progressDeadlineSeconds"], 46 * 60)
            pod = spec["template"]["spec"]
            rule, = pod["affinity"]["podAntiAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]
            self.assertEqual(rule["topologyKey"], "kubernetes.io/hostname")
            self.assertEqual(rule["labelSelector"]["matchLabels"]["app.kubernetes.io/component"], comp)
            if comp == "api":
                self.assertIn({"name": "PROXCLOUD_DB_PEER_TIMEOUT", "value": "10s"}, pod["containers"][0]["env"])

    def test_the_charts_own_pods_hold_no_more_than_they_need(self):
        docs = yaml.safe_load_all(render(*SECRETS, "-f", CHART / "values-quickstart.yaml", "--set", "keycloakConfigCli.adminPassword=validation-only",
                                         "--set", "seed.billingConfiguration.baseCurrency=EUR"))
        pods = {d["metadata"]["name"]: d["spec"]["template"]["spec"] for d in docs if d and d["kind"] in ("Deployment", "Job", "CronJob", "StatefulSet")
                and d["metadata"]["labels"].get("helm.sh/chart", "").startswith("proxcloud-")}
        self.assertGreaterEqual(len(pods), 5, sorted(pods))  # api, ui, admin and the two jobs
        for name, pod in pods.items():
            with self.subTest(name):
                self.assertIs(pod["automountServiceAccountToken"], False)
                self.assertEqual(pod["securityContext"]["seccompProfile"], {"type": "RuntimeDefault"})
                for c in pod["containers"] + pod.get("initContainers", []):
                    self.assertIs(c["securityContext"]["allowPrivilegeEscalation"], False)
                    if not name.endswith(("-ui", "-admin")):  # nginx starts as root on port 80
                        self.assertEqual(c["securityContext"]["capabilities"], {"drop": ["ALL"]})

    def test_a_stopping_console_serves_until_the_proxies_drop_it(self):
        docs = yaml.safe_load_all(render(*SECRETS, "--show-only", "templates/web/deployments.yaml"))
        pods = {d["metadata"]["name"].rsplit("-", 1)[1]: d["spec"]["template"]["spec"] for d in docs if d}
        self.assertEqual(set(pods), {"ui", "admin"})
        for name, pod in pods.items():
            with self.subTest(name):
                # A command of the image, not the sleep action: the chart allows Kubernetes 1.25, which does not have that.
                self.assertEqual(pod["containers"][0]["lifecycle"], {"preStop": {"exec": {"command": ["sleep", "5"]}}})

    def test_uploads_pass_ingress_nginx(self):
        def annotations(*args):
            return yaml.safe_load(render(*SECRETS, "--set", "api.ingress.enabled=true,api.ingress.host=api.example.org", *args,
                                         "--show-only", "templates/api/ingress.yaml"))["metadata"]["annotations"]
        nginx = "nginx.ingress.kubernetes.io/"
        self.assertEqual(annotations(), {nginx + "proxy-read-timeout": "3600", nginx + "proxy-send-timeout": "3600",
                                         nginx + "proxy-body-size": "0", nginx + "proxy-request-buffering": "off"})
        own = annotations("--set-string", r"api.ingress.annotations.nginx\.ingress\.kubernetes\.io/proxy-body-size=64m")
        self.assertEqual((own[nginx + "proxy-body-size"], own[nginx + "proxy-request-buffering"]), ("64m", "off"))

    def test_a_rollout_does_not_need_the_iso_volume_on_two_nodes(self):
        def strategy(settings, *args):
            return yaml.safe_load(render(*SECRETS, *args, "--set", settings, "--show-only", "templates/api/deployment.yaml"))["spec"].get("strategy")
        claim = "api.isoStaging.existingClaim=iso"
        stop_first = {"type": "RollingUpdate", "rollingUpdate": {"maxSurge": 0, "maxUnavailable": 1}}
        self.assertEqual(strategy(claim), stop_first)
        self.assertIsNone(strategy("api.replicas=1"))
        self.assertIsNone(strategy(claim + ",api.isoStaging.shared=true"))
        self.assertEqual(strategy(claim + ",api.strategy.type=Recreate"), {"type": "Recreate"})
        self.assertEqual(strategy(claim + ",api.isoStaging.shared=true", "-f", CHART / "values-ha.yaml"), stop_first)

    def test_upgrade_cannot_require_more_local_standbys_than_exist(self):
        # A site's last values file can override instances without clearing the preview's sync policy.
        upgrade = (*SECRETS, "--is-upgrade", "--set", "jobsMigration.mode=cutover,jobsMigration.retentionPrepared=true,"
                   "jobsMigration.producersStopped=true,jobsMigration.consumersStopped=true,"
                   "jobsMigration.drainedOrReconciled=true,jobsMigration.evidence=fixture")
        preview = (*upgrade, "-f", CHART / "values-ha.yaml")
        for override in ("cnpg.instances=1", "cnpg.instances=3,cnpg.synchronous.number=3"):
            with self.subTest(override=override):
                result = subprocess.run(["helm", "template", "regression", str(CHART), *preview, "--set", override],
                                        capture_output=True, text=True, timeout=120)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("cnpg.synchronous.number must be less than cnpg.instances", result.stderr)

        def database(*args):
            return yaml.safe_load(render(*args, "--show-only", "templates/cnpg/cluster.yaml"))["spec"]

        single = database(*upgrade, "--set", BACKUP)
        self.assertEqual(single["instances"], 1)
        self.assertNotIn("synchronous", single.get("postgresql", {}))
        self.assertTrue(single["plugins"][0]["isWALArchiver"])
        pair = database(*preview, "--set", "cnpg.synchronous.number=2")
        self.assertEqual(pair["postgresql"]["synchronous"]["number"], 2)
        for exception in ("dataDurability=preferred", "standbyNamesPre[0]=remote", "standbyNamesPost[0]=remote"):
            with self.subTest(exception=exception):
                custom = database(*preview, "--set", "cnpg.instances=1,cnpg.synchronous." + exception)
                self.assertEqual(custom["postgresql"]["synchronous"]["number"], 1)

    def test_runner_files_of_the_guide(self):
        guide = (ROOT / "docs/github-runners.md").read_text()
        block, = (b for b in re.findall(r"(?ms)^```yaml\n(.*?)^```$", guide) if "extraEnv" in b)

        def api(*args, values="{}"):
            out = subprocess.run(["helm", "template", "regression", str(CHART), *SECRETS, *args, "-f", "-",
                                  "--show-only", "templates/api/deployment.yaml"],
                                 input=values, capture_output=True, text=True, timeout=120, check=True).stdout
            return yaml.safe_load(out)["spec"]["template"]["spec"]

        self.assertNotIn("GITHUB_RUNNER", str(api()))
        for args in ((), ("-f", CHART / "values-ha.yaml")):  # the one pod template is that of every replica
            pod = api(*args, values=block)
            container, = pod["containers"]
            env = {e["name"]: e.get("value") for e in container["env"]}
            self.assertEqual((env["PROXCLOUD_TEMPLATE_UPDATES_VM_ENABLED"], env["PROXCLOUD_GITHUB_RUNNER_CONTROLLER"]), ("true", "false"))
            mount, = (m for m in container["volumeMounts"] if m["name"] == "runners")
            self.assertTrue(mount["readOnly"])
            for name, file in (("APPROVALS", "approvals"), ("SITE", "site")):
                self.assertEqual(env[f"PROXCLOUD_GITHUB_RUNNER_{name}_FILE"], f"{mount['mountPath']}/{file}.json")
            self.assertIn({"name": "runners", "secret": {"secretName": "proxcloud-runners"}}, pod["volumes"])

    def test_portal_settings_of_the_installer_reach_the_api(self):
        # The guide's own example of docs/install.md, with the two settings that have keys of their own.
        guide = (ROOT / "docs/install.md").read_text()
        example, = (b for b in re.findall(r"(?ms)^```yaml\n(.*?)^```$", guide) if "portal_values:" in b)
        config = copy.deepcopy(test_durable_jobs.DEFAULTS)
        config["portal_values"] = yaml.safe_load(example)["proxcloud"]["portal_values"]
        config["portal_values"]["api"].update(metrics={"enabled": True, "existingSecret": "scrape-token", "tlsSecret": "scrape-tls"},
                                              tracing={"endpoint": "https://collector.example.org"}, projectMetrics={"enabled": True})
        config["customer_iso"]["staging_claim"] = "iso-staging"
        config["vault_continuity"] = {"host_path": "/mnt/witness", "domain": "ab" * 32, "node": "mgmt-1"}
        sys.path.insert(0, str(ROOT / "installer/filter_plugins"))
        import portal
        self.assertEqual(portal.portal_settings_problem(config, "v0.20.0"), "")
        app, = test_durable_jobs.InstallerTests().template("app-proxcloud.yml.j2", config)
        with tempfile.NamedTemporaryFile("w", suffix=".yaml") as f:
            yaml.safe_dump(app["spec"]["source"]["helm"]["valuesObject"], f)
            f.flush()
            docs = [d for d in yaml.safe_load_all(render("-f", f.name)) if d]
        pod, = (d["spec"]["template"]["spec"] for d in docs if d["kind"] == "Deployment" and d["metadata"]["name"] == "proxcloud-api")
        env = {e["name"]: e.get("value") for e in pod["containers"][0]["env"]}
        for name, value in {"PROXCLOUD_UPLOAD_DIR": "/var/lib/proxcloud/iso-staging", "PROXCLOUD_UPLOAD_RESUMABLE": "true",
                            "PROXCLOUD_METRICS_ADDR": ":9464", "PROXCLOUD_PROJECT_METRICS_ENABLED": "true",
                            "OTEL_EXPORTER_OTLP_ENDPOINT": "https://collector.example.org",
                            "PROXCLOUD_VAULT_CONTINUITY_DOMAIN": "ab" * 32, "PROXCLOUD_VAULT_NATIVE_ADDR": ":9446",
                            "PROXCLOUD_VAULT_METERING_ENABLED": "true", "PROXCLOUD_METAL_SITE_FILE": "/etc/proxcloud/metal/site.json"}.items():
            self.assertEqual(env[name], value, name)
        self.assertEqual(pod["nodeSelector"], {"kubernetes.io/hostname": "mgmt-1"})
        volumes = {v["name"]: v for v in pod["volumes"]}
        self.assertEqual(volumes["iso-staging"]["persistentVolumeClaim"], {"claimName": "iso-staging"})
        self.assertNotIn("fsGroup", pod["securityContext"])
        self.assertEqual(volumes["metrics-tls"]["secret"]["defaultMode"], 0o444)
        self.assertEqual(volumes["vault-continuity"]["hostPath"]["path"], "/mnt/witness")
        self.assertEqual(volumes["metal-site"]["secret"]["secretName"], "proxcloud-metal-site")
        realms, = (d["data"].values() for d in docs if d["kind"] == "Secret" and d["metadata"]["name"].endswith("-keycloak-config"))
        self.assertIn("vault.example.org", str([base64.b64decode(realm) for realm in realms]))

    def test_preview_connection_budget(self):
        # A standby does not increase primary capacity. 8 + 8 + 8 lock slots per pod.
        issuer = {"enabled": True, "database": {"hostname": "regression-proxcloud-pg-rw",
                  "existingSecret": "issuer-db", "existingSecretKey": "password"}}
        limit = "PROXCLOUD_DB_MAX_CONNS"
        timeout = "PROXCLOUD_DB_PEER_TIMEOUT"

        def check(cap, *, env=None, strategy=None, keycloak=None, error=None):
            api = {"existingSecret": "fixture-api"}
            if env is not None:
                api["extraEnv"] = env
            if strategy is not None:
                api["strategy"] = strategy
            values = {"api": api, "cnpg": {"parameters": {"max_connections": cap}}, "keycloakx": keycloak or {},
                      "auth": {"main": {"issuer": "https://id.example.test/realms/clients"}}}
            result = subprocess.run(["helm", "template", "regression", str(CHART), *SECRETS, "-f", CHART / "values-ha.yaml",
                                     "-f", "-", "--show-only", "templates/api/deployment.yaml"],
                                    input=yaml.safe_dump(values), capture_output=True, text=True, timeout=120)
            if error:
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(error, result.stderr)
                return
            self.assertEqual(result.returncode, 0, result.stderr)
            entries = yaml.safe_load(result.stdout)["spec"]["template"]["spec"]["containers"][0]["env"]
            return [(e["name"], e["value"]) for e in entries if e["name"] in (limit, timeout)]

        self.assertCountEqual(check("132"), [(limit, "20"), (timeout, "10s")])
        check("131", error="pool ceiling 132")
        check("221", keycloak=issuer, error="pool ceiling 222")
        check("222", keycloak=issuer)
        check("300", keycloak={**issuer, "args": []}, error="keycloakx.args")
        check("300", keycloak={**issuer, "command": ["start", "--db-pool-max-size=99"]}, error="conflicting Keycloak")
        env = [{"name": limit, "value": "60"}]
        self.assertCountEqual(check("252", env=env), [(limit, "60"), (timeout, "10s")])
        check("300", env=env, keycloak=issuer, error="pool ceiling 342")
        for surge, ceiling in ((0, 252), ("0%", 252), (1, 336), ("25%", 336), (None, 336), ("34%", 420)):
            with self.subTest(surge=surge):
                check("251", env=env, strategy={"rollingUpdate": {"maxSurge": surge}}, error=f"pool ceiling {ceiling}")
        for cap in (None, "0", 300, "unbounded"):
            check(cap, error="cnpg.parameters.max_connections must be")
        for invalid in (env * 2, [{"name": limit, "value": "0"}], [{"name": limit, "valueFrom": {}}]):
            check("300", env=invalid, error="set PROXCLOUD_DB_MAX_CONNS once")

    def test_preview_routes_and_bundled_issuer(self):
        docs = list(yaml.safe_load_all(render(*SECRETS, "-f", CHART / "values-ha.yaml", "--set",
            "gateway.enabled=true,gateway.parentRefs[0].name=edge,gateway.hostnames.api=api.example.test,"
            "gateway.hostnames.ui=ui.example.test,gateway.hostnames.admin=admin.example.test,"
            "auth.main.issuer=https://id.example.test/realms/clients,auth.admin.issuer=https://id.example.test/realms/master,"
            "keycloakx.enabled=true,keycloakx.database.hostname=regression-proxcloud-pg-rw,"
            "keycloakx.database.existingSecret=issuer-db,keycloakx.database.existingSecretKey=password,"
            "keycloakx.httpRoute.enabled=true,keycloakx.httpRoute.parentRefs[0].name=edge,"
            "keycloakx.httpRoute.hostnames[0]=id.example.test,api.csiGateway.enabled=true,"
            "api.csiGateway.service.loadBalancerIP=192.0.2.40,api.csiGateway.allowedCIDRs[0]=192.0.2.64/28,"
            "api.csiGateway.service.loadBalancerClass=example.test/private")))

        def specs(kind):
            return {d["metadata"]["name"]: d["spec"] for d in docs if d["kind"] == kind}

        issuer, = specs("StatefulSet").values()
        self.assertEqual(issuer["replicas"], 3)
        pod = issuer["template"]["spec"]
        rule, = pod["affinity"]["podAntiAffinity"]["requiredDuringSchedulingIgnoredDuringExecution"]
        self.assertEqual(rule["topologyKey"], "kubernetes.io/hostname")
        self.assertEqual(rule["labelSelector"]["matchLabels"], issuer["selector"]["matchLabels"])
        container = pod["containers"][0]
        self.assertIn("start", container["command"])
        self.assertIn("--db-pool-max-size=30", container["args"])
        self.assertIn("--spi-connections-jpa--quarkus--async-commit=false", container["args"])
        self.assertIn({"name": "KC_CACHE_STACK", "value": "jdbc-ping"}, container["env"])
        services = specs("Service")
        budgets = specs("PodDisruptionBudget")
        routes = specs("HTTPRoute")
        self.assertEqual(len(routes), 4)
        for name, workload in (specs("Deployment") | specs("StatefulSet")).items():
            selector = workload["selector"]
            self.assertEqual(budgets[name], {"selector": selector, "maxUnavailable": 1})
            target = name + "-http" if name == "regression-keycloakx" else name
            self.assertEqual(services[target]["selector"], selector["matchLabels"])
            http, = (p["port"] for p in services[target]["ports"] if p["name"] == "http")
            self.assertEqual(routes[name]["parentRefs"], [{"name": "edge"}])
            self.assertEqual(routes[name]["rules"][0]["backendRefs"], [{"name": target, "port": http}])

        gateway = services["regression-proxcloud-csi-gateway"]
        self.assertEqual(gateway["selector"], services["regression-proxcloud-api"]["selector"])
        self.assertEqual(gateway["externalTrafficPolicy"], "Local")
        self.assertEqual(gateway["loadBalancerClass"], "example.test/private")
        self.assertEqual(gateway["ports"], [{"name": "csi-gateway", "port": 8443, "targetPort": "csi-gateway"}])
        policy = specs("NetworkPolicy")["regression-proxcloud-api-csi-gateway"]
        self.assertEqual(policy["podSelector"]["matchLabels"], gateway["selector"])
        self.assertEqual(policy["ingress"][1], {"from": [{"ipBlock": {"cidr": "192.0.2.64/28"}}], "ports": [{"port": 8443}]})

    def test_the_bundled_keycloak_has_one_public_address(self):
        issuers = {"main": {"issuer": "https://id.example.test/realms/clients"}, "admin": {"issuer": "https://id.example.test/realms/master"}}
        command = yaml.safe_load((CHART / "values.yaml").read_text())["keycloakx"]["command"]
        self.assertNotIn("--hostname-strict=false", command)
        old = [*command, "--hostname-strict=false"]  # what a site copied from the values of an older chart

        def keycloak(auth, **kc):
            done = subprocess.run(["helm", "template", "regression", str(CHART), *SECRETS, "-f", "-"], capture_output=True, text=True, timeout=120,
                                  input=yaml.safe_dump({"auth": auth, "keycloakx": {"enabled": True, "database": {"hostname": "db"}, **kc}}))
            if done.returncode:
                self.assertIn("the bundled Keycloak has no fixed public address", done.stderr)
                self.assertIn("--hostname=https://<issuer host> and --hostname-backchannel-dynamic=true", done.stderr)
                return None
            docs = [d for d in yaml.safe_load_all(done.stdout) if d]
            container, = (c for d in docs if d["kind"] == "StatefulSet" for c in d["spec"]["template"]["spec"]["containers"])
            own = [d["data"] for d in docs if d["kind"] == "ConfigMap" and d["metadata"]["name"] == "regression-keycloak-hostname"]
            return own, [e["configMapRef"]["name"] for e in container["envFrom"] or []]

        pinned = ([{"KC_HOSTNAME": "https://id.example.test", "KC_HOSTNAME_BACKCHANNEL_DYNAMIC": "true"}], ["regression-keycloak-hostname"])
        self.assertEqual(keycloak(issuers), pinned)
        self.assertEqual(keycloak(issuers, command=old), pinned)
        self.assertEqual(keycloak({"main": {"issuer": "https://x.test/auth/realms/a/"}})[0][0]["KC_HOSTNAME"], "https://x.test/auth")
        # The site's own word, wherever it is, stays the only one.
        for own in ({"command": [*command, "--hostname=https://id.example.test"]}, {"args": ["--hostname", "https://id.example.test"]},
                    {"extraEnv": "- {name: KC_HOSTNAME, value: https://id.example.test}"}):
            for auth in ({}, issuers):
                with self.subTest(own=own, auth=auth):
                    self.assertEqual(keycloak(auth, **own)[0], [])
        two = {**issuers, "admin": {"issuer": "https://staff.example.test/realms/master"}}
        self.assertEqual(keycloak(two, command=old)[0], [])  # said in the site's own values: no longer the default
        for auth, kc in (({}, {}), ({}, {"command": old}), (two, {}), (issuers, {"extraEnvFrom": "- secretRef: {name: mine}"}),
                         ({}, {"extraEnv": "- {name: KC_HOSTNAME_STRICT, value: 'false'}"})):
            with self.subTest(auth=auth, kc=kc):
                self.assertIsNone(keycloak(auth, **kc))

    def test_monitoring_switches_are_independent(self):
        old = "api.metrics=null,api.tracing=null,api.projectMetrics=null"
        self.assertEqual(render(*SECRETS, "--set", old), render(*SECRETS))
        metrics = {"enabled": True, "existingSecret": "scrape-token"}
        for name, settings, keys in (
                ("metrics", metrics, {"PROXCLOUD_METRICS_ADDR", "PROXCLOUD_METRICS_TOKEN"}),
                ("tracing", {"endpoint": "https://collector.example.org", "sampler": "traceidratio", "samplerArg": 0},
                 {"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_TRACES_SAMPLER", "OTEL_TRACES_SAMPLER_ARG"}),
                ("projectMetrics", {"enabled": True}, {"PROXCLOUD_PROJECT_METRICS_ENABLED"})):
            with self.subTest(name=name):
                docs = test_durable_jobs.render({"api": {name: settings}})
                env = test_durable_jobs.api_env(docs)
                self.assertEqual({k for k in env if "METRICS" in k or k.startswith("OTEL_")}, keys)
                self.assertNotIn("ServiceMonitor", {d["kind"] for d in docs})
                policies = [d["spec"] for d in docs if d["kind"] == "NetworkPolicy"]
                if name == "metrics":
                    self.assertEqual(env["PROXCLOUD_METRICS_ADDR"]["value"], ":9464")
                    policy, = policies
                    # Empty peers must omit the rule: `from: []` would admit everyone.
                    self.assertEqual(policy["ingress"], [{"ports": [{"port": 8080}, {"port": 8081}]}])
                else:
                    self.assertFalse(policies)
                    self.assertNotIn("9464", str(docs))
                if name == "tracing":
                    self.assertEqual(env["OTEL_TRACES_SAMPLER_ARG"]["value"], "0")
        docs = test_durable_jobs.render({"api": {"metrics": {**metrics, "serviceMonitor": {"enabled": True}}}})
        monitor, = (d["spec"] for d in docs if d["kind"] == "ServiceMonitor")
        endpoint, = monitor["endpoints"]
        self.assertEqual(endpoint["scheme"], "http")
        self.assertNotIn("tlsConfig", endpoint)
        # The alerts and the dashboard look for these, as scrape.yaml sets them.
        self.assertEqual({r["targetLabel"]: r["replacement"] for r in endpoint["relabelings"]}, {"job": "proxcloud-api", "site": "pc-test/regression"})

    def test_monitoring_rules_are_the_shipped_file(self):
        metrics = {"enabled": True, "existingSecret": "scrape-token"}
        plain = test_durable_jobs.render({"api": {"metrics": metrics}})
        docs = test_durable_jobs.render({"api": {"metrics": {**metrics, "prometheusRule": {"enabled": True, "labels": {"release": "monitoring"}}}}})
        rule, = (d for d in docs if d["kind"] == "PrometheusRule")
        self.assertEqual([d for d in docs if d != rule], plain)
        self.assertEqual(rule["metadata"]["labels"]["release"], "monitoring")
        self.assertEqual(rule["spec"], yaml.safe_load((CHART / "files/monitoring/alerts.yaml").read_text()))

    def test_monitoring_volumes_can_be_the_only_mount(self):
        for name, api in (("metrics-tls", {"metrics": {"enabled": True, "existingSecret": "scrape-token", "tlsSecret": "scrape-tls"}}),
                          ("otel-ca", {"tracing": {"endpoint": "https://collector.example.org", "caSecret": "collector-ca"}})):
            docs = test_durable_jobs.render({"api": api})
            pod, = (d["spec"]["template"]["spec"] for d in docs if d["kind"] == "Deployment" and d["metadata"]["name"].endswith("-api"))
            self.assertEqual([v["name"] for v in pod["volumes"]], [name])
            self.assertEqual([m["name"] for m in pod["containers"][0]["volumeMounts"]], [name])

    def test_monitoring_guide_and_private_listeners(self):
        guide = (ROOT / "docs/monitoring.md").read_text()
        block, = (b for b in re.findall(r"(?ms)^```yaml\n(.*?)^```$", guide) if "serviceMonitor:" in b)
        values = yaml.safe_load(block)
        api = values["api"]
        for ha in (False, True):
            with self.subTest(ha=ha):
                if ha:
                    api["metrics"]["port"] = 9465
                    api["csiGateway"] = {"enabled": True, "url": "https://gateway.example.org:8443", "allowedCIDRs": ["192.0.2.0/28"]}
                    api["vaultNative"] = {"enabled": True, "existingSecret": "vault-tls", "allowedSources": ["192.0.2.16/32"]}
                    api["extraEnv"] = [{"name": "PROXCLOUD_PLATFORM_ENABLED", "value": "true"}]
                docs = test_durable_jobs.render(values, values_file="values-ha.yaml" if ha else None)
                pod, = (d["spec"]["template"]["spec"] for d in docs if d["kind"] == "Deployment" and d["metadata"]["name"].endswith("-api"))
                container, = pod["containers"]
                env = test_durable_jobs.api_env(docs)
                port = 9465 if ha else 9464
                self.assertEqual(env["PROXCLOUD_METRICS_ADDR"]["value"], f":{port}")
                self.assertEqual(env["PROXCLOUD_PROJECT_METRICS_ENABLED"]["value"], "true")
                self.assertIn({"name": "metrics", "containerPort": port}, container["ports"])
                self.assertEqual(env["OTEL_EXPORTER_OTLP_ENDPOINT"]["value"], api["tracing"]["endpoint"])
                self.assertEqual(env["OTEL_TRACES_SAMPLER"]["value"], "parentbased_traceidratio")
                self.assertEqual(env["OTEL_TRACES_SAMPLER_ARG"]["value"], "0.1")
                for name, key, secret in (("PROXCLOUD_METRICS_TLS_CERT", "tls.crt", api["metrics"]["tlsSecret"]),
                                          ("PROXCLOUD_METRICS_TLS_KEY", "tls.key", api["metrics"]["tlsSecret"]),
                                          ("OTEL_EXPORTER_OTLP_CERTIFICATE", "ca.crt", api["tracing"]["caSecret"])):
                    mount, = (m for m in container["volumeMounts"] if m["mountPath"] + "/" + key == env[name]["value"])
                    self.assertTrue(mount["readOnly"])
                    self.assertNotIn("subPath", mount)
                    volume, = (v["secret"] for v in pod["volumes"] if v["name"] == mount["name"])
                    self.assertEqual(volume["secretName"], secret)
                    self.assertIn({"key": key, "path": key}, volume["items"])

                services = [d for d in docs if d["kind"] == "Service"]
                service, = (d for d in services if any(p["name"] == "metrics" for p in d["spec"]["ports"]))
                public, = (d for d in services if d["metadata"]["name"].endswith("-api"))
                spec = service["spec"]
                self.assertIsNot(service, public)
                self.assertEqual((spec["type"], spec["clusterIP"], spec["selector"]), ("ClusterIP", "None", public["spec"]["selector"]))
                self.assertEqual(spec["ports"], [{"name": "metrics", "port": port, "targetPort": "metrics"}])
                monitor, = (d for d in docs if d["kind"] == "ServiceMonitor")
                self.assertEqual(monitor["metadata"]["labels"]["release"], "monitoring")
                match = monitor["spec"]["selector"]["matchLabels"]
                self.assertEqual([d for d in services if match.items() <= d["metadata"].get("labels", {}).items()], [service])
                self.assertEqual(monitor["spec"]["sampleLimit"], 20000)
                endpoint, = monitor["spec"]["endpoints"]
                self.assertEqual((endpoint["port"], endpoint["scheme"], endpoint["path"]), ("metrics", "https", "/metrics"))
                self.assertEqual(endpoint["authorization"], {"type": "Bearer", "credentials": env["PROXCLOUD_METRICS_TOKEN"]["valueFrom"]["secretKeyRef"]})
                self.assertEqual(endpoint["tlsConfig"], {"serverName": service["metadata"]["name"] + ".pc-test.svc"})

                policies = [d["spec"] for d in docs if d["kind"] == "NetworkPolicy"]
                self.assertEqual(len(policies), 3 if ha else 1)
                for policy in policies:
                    self.assertEqual(policy["podSelector"], {"matchLabels": spec["selector"]})
                    self.assertEqual(policy["policyTypes"], ["Ingress"])
                    self.assertIn({"ports": [{"port": 8080}, {"port": 8081}]}, policy["ingress"])
                rules = [(p["port"], r.get("from")) for policy in policies for r in policy["ingress"] for p in r["ports"]
                         if p["port"] not in (8080, 8081)]
                expected = [(port, api["metrics"]["from"])]
                if ha:
                    expected.extend([(8443, [{"ipBlock": {"cidr": "192.0.2.0/28"}}]), (9446, [{"ipBlock": {"cidr": "192.0.2.16/32"}}])])
                self.assertCountEqual(rules, expected)

    def test_monitoring_refusals(self):
        metrics = {"enabled": True, "existingSecret": "scrape-token", "tlsSecret": "scrape-tls"}
        tracing = {"endpoint": "https://collector.example.org", "headersSecret": "collector", "caSecret": "collector-ca",
                   "sampler": "traceidratio", "samplerArg": "0.1"}
        for api, error in (
                ({"metrics": {"enabled": True}}, "api.metrics.existingSecret"),
                ({"metrics": {"enabled": "false"}}, "api.metrics.enabled"),
                ({"metrics": {**metrics, "serviceMonitor": {"enabled": "false"}}}, "api.metrics.serviceMonitor.enabled"),
                ({"metrics": {**metrics, "prometheusRule": {"enabled": "false"}}}, "api.metrics.prometheusRule.enabled"),
                ({"projectMetrics": {"enabled": "false"}}, "api.projectMetrics.enabled"),
                ({"tracing": {"headersSecret": "collector"}}, "api.tracing.endpoint"),
                ({"tracing": {"caSecret": "collector-ca"}}, "api.tracing.endpoint"),
                ({"tracing": {"endpoint": "https://collector.example.org?MARKER"}}, "api.tracing.endpoint")):
            with self.subTest(api=api):
                test_durable_jobs.render({"api": api}, error=error)
        for port in (0, 65536, "invalid", 8080, 8081, 8443, 9446):
            with self.subTest(port=port):
                test_durable_jobs.render({"api": {"metrics": {**metrics, "port": port},
                    "csiGateway": {"enabled": True, "url": "https://gateway.example.org:8443"},
                    "vaultNative": {"enabled": True, "existingSecret": "vault-tls", "allowedSources": ["192.0.2.16/32"]}}}, error="api.metrics.port")
        for name in ("PROXCLOUD_METRICS_ADDR", "PROXCLOUD_METRICS_TOKEN", "PROXCLOUD_METRICS_TLS_CERT", "PROXCLOUD_METRICS_TLS_KEY",
                     "PROXCLOUD_PROJECT_METRICS_ENABLED", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_HEADERS",
                     "OTEL_EXPORTER_OTLP_CERTIFICATE", "OTEL_TRACES_SAMPLER", "OTEL_TRACES_SAMPLER_ARG"):
            with self.subTest(name=name):
                duplicate = {"name": name, "valueFrom": {"secretKeyRef": {"name": "other", "key": "setting"}}}
                test_durable_jobs.render({"api": {"metrics": metrics, "projectMetrics": {"enabled": True}, "tracing": tracing,
                                                   "extraEnv": [duplicate]}}, error="api.extraEnv")
        for name in ("PROXCLOUD_METRICS_TOKEN", "OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_TRACES_HEADERS"):
            with self.subTest(name=name):
                result = subprocess.run(["helm", "template", "regression", str(CHART), *SECRETS, "--set",
                                         f"api.extraEnv[0].name={name},api.extraEnv[0].value=MARKER"], capture_output=True, text=True, timeout=120)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("Secret reference", result.stderr)
                self.assertNotIn("MARKER", result.stdout + result.stderr)

    def test_no_credential_outside_a_secret(self):
        realm = '{"realm": "x", "clients": [{"secret": "MARKER"}]}'
        values = {"realmImport": {"json": realm}, "auth": {"main": {"issuer": "https://id.example.test/realms/clients"}},
                  "keycloakConfigCli": {"enabled": True, "adminPassword": "MARKER", "extraRealms": {"own.json": realm}},
                  "api": {"selfUrls": {"ui": "https://app.example.test"}, "billing": {"token": "MARKER-out", "callbackToken": "MARKER-back"},
                          "metrics": {"enabled": True, "existingSecret": "scrape-token", "token": "MARKER"},
                          "tracing": {"endpoint": "https://collector.example.org", "headersSecret": "collector", "headers": "MARKER"}}}
        checksums = set()
        for existing in ("", "own-api-secret"):
            values["api"]["existingSecret"] = existing
            for token in ("MARKER-out", "MARKER-new", 4711):
                values["api"]["billing"]["token"] = token
                out = subprocess.run(["helm", "template", "regression", str(CHART), *SECRETS, "-f", "-"], input=yaml.safe_dump(values),
                                     capture_output=True, text=True, timeout=120, check=True).stdout
                docs = [d for d in yaml.safe_load_all(out) if d]
                self.assertEqual([d["metadata"]["name"] for d in docs if d["kind"] != "Secret" and "MARKER" in str(d)], [])
                secrets = {d["metadata"]["name"]: d.get("stringData") or {k: base64.b64decode(v).decode() for k, v in d["data"].items()}
                           for d in docs if d["kind"] == "Secret"}
                # Helm 3 leaves a key that is gone from stringData in the live Secret, and the realm Job imports every file.
                self.assertEqual([d["metadata"]["name"] for d in docs if d["kind"] == "Secret" and "stringData" in d
                                  and d["metadata"]["name"].endswith(("-keycloak-config", "-api-billing"))], [])
                self.assertEqual(yaml.safe_load(secrets["regression-proxcloud-realm-import"]["realm.json"]), yaml.safe_load(realm))
                self.assertIn("MARKER", secrets["regression-proxcloud-keycloak-config"]["own.json"])
                job, = (d["spec"]["template"]["spec"] for d in docs if d["kind"] == "Job" and d["metadata"]["name"].endswith("keycloak-config-cli"))
                self.assertEqual(job["volumes"], [{"name": "config", "secret": {"secretName": "regression-proxcloud-keycloak-config"}}])
                api, = (d["spec"]["template"] for d in docs if d["kind"] == "Deployment" and d["metadata"]["name"].endswith("-api"))
                refs = {e["name"]: e["valueFrom"]["secretKeyRef"] for e in api["spec"]["containers"][0]["env"] if "_BILLING_" in e["name"] and "valueFrom" in e}
                self.assertEqual({n: secrets[r["name"]][r["key"]] for n, r in refs.items()},
                                 {"PROXCLOUD_BILLING_TOKEN": str(token), "PROXCLOUD_BILLING_CALLBACK_TOKEN": "MARKER-back"})
                env = test_durable_jobs.api_env(docs)
                for key, name, field in (("PROXCLOUD_METRICS_TOKEN", "scrape-token", "token"), ("OTEL_EXPORTER_OTLP_HEADERS", "collector", "headers")):
                    self.assertEqual(env[key], {"name": key, "valueFrom": {"secretKeyRef": {"name": name, "key": field}}})
                    self.assertNotIn(name, secrets)
                checksums.add((token, api["metadata"]["annotations"]["checksum/api-billing"]))
        self.assertEqual(len(checksums), 3)  # a changed token restarts the API

    def test_preview_gateway_refusals(self):
        for setting, error in (("externalTrafficPolicy=Cluster", "must be Local"),
                               ("type=NodePort,api.csiGateway.service.loadBalancerClass=private", "requires a LoadBalancer")):
            with self.subTest(setting=setting):
                result = subprocess.run(["helm", "template", "regression", str(CHART), *SECRETS, "-f", CHART / "values-ha.yaml",
                                         "--set", "api.csiGateway.enabled=true,api.csiGateway.url=https://gateway.example.test:8443,"
                                         "api.csiGateway.service." + setting], capture_output=True, text=True, timeout=120)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(error, result.stderr)

    def test_independent_overrides(self):
        docs = list(yaml.safe_load_all(render(*SECRETS, "--set-string", "cnpg.parameters.max_connections=150", "--set",
                                            "api.strategy.type=Recreate,ui.progressDeadlineSeconds=900,admin.podDisruptionBudget.minAvailable=1")))
        cluster, = (d["spec"] for d in docs if d["kind"] == "Cluster")
        self.assertEqual(cluster["postgresql"], {"parameters": {"max_connections": "150"}})
        deployments = {d["metadata"]["labels"]["app.kubernetes.io/component"]: d["spec"] for d in docs if d["kind"] == "Deployment"}
        self.assertEqual(deployments["api"]["strategy"], {"type": "Recreate"})
        self.assertNotIn("progressDeadlineSeconds", deployments["api"])
        self.assertEqual(deployments["ui"]["progressDeadlineSeconds"], 900)
        self.assertNotIn("strategy", deployments["ui"])
        budget, = (d["spec"] for d in docs if d["kind"] == "PodDisruptionBudget")
        self.assertEqual(budget, {"minAvailable": 1, "selector": deployments["admin"]["selector"]})

    def test_gateway_extra_hosts_change_only_the_leaf(self):
        base = (*SECRETS, "--set", "api.csiGateway.enabled=true,api.csiGateway.url=https://gw.example.test:8443")
        expected = list(yaml.safe_load_all(render(*base)))
        leaf, = (d["spec"] for d in expected if d["kind"] == "Certificate" and not d["spec"].get("isCA"))
        leaf["dnsNames"].append("old.example.test")
        leaf["ipAddresses"] = ["192.0.2.50", "2001:db8::1"]
        hosts = "api.csiGateway.extraHosts={192.0.2.50,old.example.test,2001:db8::1,gw.example.test}"
        self.assertEqual(list(yaml.safe_load_all(render(*base, "--set", hosts))), expected)

    def test_cnpg_backup(self):
        base = (*SECRETS, "--set", "cnpg.clusterName=portal-db")
        docs = list(yaml.safe_load_all(render(*base, "--set",
            "cnpg.backup.enabled=true,cnpg.backup.s3.destinationPath=s3://cnpg-backups/portal/site,"
            "cnpg.backup.s3.endpoint=https://backup.example.test,cnpg.backup.s3.credsSecret=backup-writer,"
            "cnpg.backup.s3.caCertSecret=backup-ca,cnpg.backup.s3.pathStyle=true,cnpg.backup.retentionDays=14",
            "--set-string", "cnpg.backup.schedule=0 10 3 * * *")))
        original = list(yaml.safe_load_all(render(*base)))
        cluster, = (d for d in original if d["kind"] == "Cluster")
        store, = (d for d in docs if d["kind"] == "ObjectStore")
        schedule, = (d for d in docs if d["kind"] == "ScheduledBackup")
        plugin = "barman-cloud.cloudnative-pg.io"
        self.assertEqual(store["metadata"]["name"], "portal-db-store")
        self.assertEqual(store["spec"], {"retentionPolicy": "14d", "configuration": {
            "destinationPath": "s3://cnpg-backups/portal/site",
            "endpointURL": "https://backup.example.test",
            "endpointCA": {"name": "backup-ca", "key": "ca.crt"},
            "s3Credentials": {
                "accessKeyId": {"name": "backup-writer", "key": "ACCESS_KEY_ID"},
                "secretAccessKey": {"name": "backup-writer", "key": "ACCESS_SECRET_KEY"},
            },
            "data": {"compression": "snappy", "additionalCommandArgs": ["--addressing-style=path"],
                     "restoreAdditionalCommandArgs": ["--addressing-style=path"]},
            "wal": {"compression": "snappy", "archiveAdditionalCommandArgs": ["--addressing-style=path"],
                    "restoreAdditionalCommandArgs": ["--addressing-style=path"]},
        }})
        self.assertEqual(schedule["spec"], {
            "schedule": "0 10 3 * * *", "cluster": {"name": "portal-db"}, "method": "plugin",
            "pluginConfiguration": {"name": plugin}, "backupOwnerReference": "self", "immediate": True,
        })
        cluster["spec"]["plugins"] = [{"name": plugin, "isWALArchiver": True,
                                       "parameters": {"barmanObjectName": "portal-db-store"}}]
        # No generated S3 Secret, PostgreSQL image change, or other changes to the release.
        self.assertEqual([d for d in docs if d["kind"] not in ("ObjectStore", "ScheduledBackup")], original)

    def test_cnpg_backup_stage_wal_before_first_backup(self):
        configs = (*SECRETS, "--set", "cnpg.backup.enabled=true,cnpg.backup.s3.credsSecret=backup-writer,"
                   "cnpg.backup.s3.destinationPath=s3://cnpg-backups/portal")
        docs = list(yaml.safe_load_all(render(*configs, "--set-string", "cnpg.backup.schedule=")))
        self.assertNotIn("ScheduledBackup", {d["kind"] for d in docs})
        store, = (d["spec"] for d in docs if d["kind"] == "ObjectStore")
        self.assertEqual(store["retentionPolicy"], "30d")
        self.assertNotIn("endpointURL", store["configuration"])
        self.assertNotIn("endpointCA", store["configuration"])
        self.assertEqual(store["configuration"]["data"], {"compression": "snappy"})
        self.assertEqual(store["configuration"]["wal"], {"compression": "snappy"})
        cluster, = (d["spec"] for d in docs if d["kind"] == "Cluster")
        self.assertTrue(cluster["plugins"][0]["isWALArchiver"])
        with_schedule = list(yaml.safe_load_all(render(*configs)))
        schedule, = (d for d in with_schedule if d["kind"] == "ScheduledBackup")
        self.assertEqual(schedule["metadata"]["annotations"]["argocd.argoproj.io/sync-wave"], "1")
        self.assertEqual(schedule["spec"]["schedule"], "0 0 2 * * *")
        self.assertTrue(schedule["spec"]["immediate"])
        self.assertEqual([d for d in with_schedule if d["kind"] != "ScheduledBackup"], docs)

    def test_cnpg_backup_invalid_config(self):
        configured = BACKUP
        for override, error in (
            ("cnpg.enabled=false", "requires cnpg.enabled"),
            ("cnpg.backup.s3.destinationPath=", "cnpg.backup.s3.destinationPath"),
            ("cnpg.backup.s3.credsSecret=", "cnpg.backup.s3.credsSecret"),
            ("cnpg.backup.s3.endpoint=https://key:secret@backup.example.test", "cnpg.backup.s3.endpoint"),
            ("cnpg.backup.s3.caCertSecret=backup-ca,cnpg.backup.s3.endpoint=http://backup.example.test", "requires HTTPS"),
            ("cnpg.backup.s3.endpoint=http://backup.example.test", "cnpg.backup.s3.allowInsecureEndpoint"),
            ("cnpg.backup.schedule=10 3 * * *", "six-field"),
            ("cnpg.backup.retentionDays=0", "cnpg.backup.retentionDays"),
        ):
            with self.subTest(error=error):
                result = subprocess.run(["helm", "template", "regression", str(CHART), *SECRETS,
                                         "--set", configured + "," + override], capture_output=True,
                                        text=True, timeout=120)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(error, result.stderr)
                self.assertNotIn("key:secret", result.stderr)
        docs = yaml.safe_load_all(render(*SECRETS, "--set", configured + ",cnpg.backup.s3.endpoint=http://backup.example.test,"
                                         "cnpg.backup.s3.allowInsecureEndpoint=true"))
        store, = (d["spec"] for d in docs if d["kind"] == "ObjectStore")
        self.assertEqual(store["configuration"]["endpointURL"], "http://backup.example.test")

    def test_an_smtp_host_needs_a_sender(self):
        host, sender = {"smtp": {"host": "smtp.example.com"}}, {"from": "no-reply@example.com"}

        def env(name, value):
            return {"name": "PROXCLOUD_MAIL_" + name, **(value if isinstance(value, dict) else {"value": value})}
        secret = {"valueFrom": {"secretKeyRef": {"name": "mail", "key": "value"}}}
        for mail, extra, sends in (  # None: refused, else whether the API gets a host and a sender
            (host, [], None),
            (host, [env("FROM", "")], None),
            (host, [env("FROM", " ")], None),
            (host | sender, [env("FROM", "")], None),
            ({}, [env("SMTP_HOST", "smtp.example.com")], None),
            ({}, [env("SMTP_HOST", secret)], None),
            (host | sender, [], True),
            (host, [env("FROM", "no-reply@example.com")], True),
            (host, [env("FROM", secret)], True),
            (host | sender, [env("FROM", ""), env("FROM", "no-reply@example.com")], True),
            (sender, [env("SMTP_HOST", "smtp.example.com")], True),
            ({}, [env("SMTP_HOST", secret), env("FROM", secret)], True),
            (host, [env("SMTP_HOST", "")], False),
            (sender, [], False),
        ):
            with self.subTest(mail=mail, extra=extra), tempfile.NamedTemporaryFile("w", suffix=".yaml") as values:
                yaml.safe_dump({"api": {"mail": mail, "extraEnv": extra}}, values)
                values.flush()
                result = subprocess.run(["helm", "template", "regression", str(CHART), *SECRETS, "-f", values.name],
                                        capture_output=True, text=True, timeout=120)
                if sends is None:
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("the SMTP host needs a sender address", result.stderr)
                    continue
                self.assertEqual(result.returncode, 0, result.stderr)
                got = {e["name"]: e.get("value") or e.get("valueFrom") for d in yaml.safe_load_all(result.stdout)
                       if d and d["kind"] == "Deployment" for c in d["spec"]["template"]["spec"]["containers"]
                       for e in c.get("env", [])}  # the last entry of a name wins, as in the container
                self.assertEqual(bool(got.get("PROXCLOUD_MAIL_SMTP_HOST") and got.get("PROXCLOUD_MAIL_FROM")), sends)

    def test_an_upgrade_keeps_the_sender_of_extra_env(self):
        # Helm merges env by name: a second entry that comes or goes in an upgrade breaks the Deployment or loses both.
        mine = {"name": "PROXCLOUD_MAIL_FROM", "valueFrom": {"secretKeyRef": {"name": "mail", "key": "from"}}}
        host = {"name": "PROXCLOUD_MAIL_SMTP_HOST", "value": "smtp.example.com"}
        chart = {"smtp": {"host": "smtp.example.com"}}
        sender = "no-reply@example.com"
        for mail, extra, want in (  # want: what earlier versions rendered, but for the last
            ({"from": sender}, [host, mine], [mine]),
            ({}, [host, mine], [mine]),
            (chart, [mine], [{"name": mine["name"], "value": ""}, mine]),
            (chart | {"from": sender}, [mine], [{"name": mine["name"], "value": sender}, mine]),
            ({"from": sender}, [host], [{"name": mine["name"], "value": sender}]),
        ):
            with self.subTest(mail=mail, extra=extra), tempfile.NamedTemporaryFile("w", suffix=".yaml") as values:
                yaml.safe_dump({"api": {"mail": mail, "extraEnv": extra}}, values)
                values.flush()
                got = [e for d in yaml.safe_load_all(render(*SECRETS, "-f", values.name))
                       if d and d["kind"] == "Deployment" for c in d["spec"]["template"]["spec"]["containers"]
                       for e in c.get("env", []) if e["name"] == mine["name"]]
                self.assertEqual(got, want)

    def test_cnpg_backup_alerts_opt_in(self):
        base = (*SECRETS, "-f", CHART / "values-ha.yaml", "--set", BACKUP + ",cnpg.clusterName=portal-db")
        original = list(yaml.safe_load_all(render(*base)))
        alerts = list(yaml.safe_load_all(render(*base, "--set", "cnpg.backup.alerts.enabled=true,"
                                                "cnpg.backup.alerts.labels.release=monitoring")))
        rule, = (d for d in alerts if d["kind"] == "PrometheusRule")
        self.assertEqual([d for d in alerts if d != rule], original)
        self.assertEqual(rule["metadata"]["labels"]["release"], "monitoring")
        group, = rule["spec"]["groups"]
        self.assertEqual(group["name"], "pc-test.portal-db.backups")
        stale, failed, wal = group["rules"]
        self.assertIn("> 93600", stale["expr"])
        self.assertEqual(wal["expr"], 'max(cnpg_collector_pg_wal_archive_status'
                         '{namespace="pc-test",pod=~"portal-db-[0-9]+",value="ready"}) > 32')
        for alert in (stale, failed):
            self.assertIn('{namespace="pc-test",pod=~"portal-db-[0-9]+"}', alert["expr"])
            self.assertEqual(alert["for"], "10m")
        cluster, = (d["spec"] for d in alerts if d["kind"] == "Cluster")
        self.assertTrue(cluster["postgresql"]["synchronous"]["failoverQuorum"])
        self.assertTrue(cluster["plugins"][0]["isWALArchiver"])
        for flag, override, error in (
            ("--set", "cnpg.backup.enabled=false,cnpg.backup.alerts.enabled=true", "requires enabled backups"),
            ("--set", "cnpg.backup.alerts.enabled=true,cnpg.backup.schedule=", "nonempty schedule"),
            ("--set", "cnpg.backup.alerts.enabled=true,cnpg.backup.alerts.maxAgeSeconds=0", "maxAgeSeconds"),
            ("--set-string", "cnpg.backup.enabled=false", "cnpg.backup.enabled must be a boolean"),
            ("--set-string", "cnpg.backup.alerts.enabled=false", "alerts.enabled must be a boolean"),
            ("--set-string", "cnpg.backup.s3.allowInsecureEndpoint=false", "allowInsecureEndpoint must be a boolean"),
        ):
            with self.subTest(override=override):
                result = subprocess.run(["helm", "template", "regression", str(CHART), *base, flag, override],
                                        capture_output=True, text=True, timeout=120)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(error, result.stderr)

    @unittest.skipUnless(shutil.which("promtool"), "optional promtool for PromQL evaluation")
    def test_cnpg_backup_alert_expressions(self):
        docs = yaml.safe_load_all(render(*SECRETS, "--set", BACKUP + ",cnpg.clusterName=portal-db,"
                                       "cnpg.backup.alerts.enabled=true,cnpg.backup.alerts.maxAgeSeconds=1800"))
        spec, = (d["spec"] for d in docs if d["kind"] == "PrometheusRule")
        stale, failed, wal = spec["groups"][0]["rules"]

        def series(value, pod="portal-db-1", namespace="pc-test", metric="available"):
            return {"series": f'barman_cloud_cloudnative_pg_io_last_{metric}_backup_timestamp'
                              f'{{namespace="{namespace}",pod="{pod}"}}', "values": f"{value}x60"}

        def case(inputs, firing=None):
            return {"interval": "1m", "input_series": inputs, "alert_rule_test": [
                {"eval_time": "60m", "alertname": rule["alert"], "exp_alerts": [
                    {"exp_labels": rule["labels"], "exp_annotations": rule["annotations"]}
                ] if firing == rule else []} for rule in (stale, failed, wal)]}

        def ready(value):
            return {"series": 'cnpg_collector_pg_wal_archive_status{namespace="pc-test",pod="portal-db-1",value="ready"}',
                    "values": f"{value}x60"}


        tests = [case([], stale), case([series(0)], stale), case([series(600)], stale),
                 case([series(3000, namespace="other"), series(3000, pod="portal-db-2-backup")], stale),
                 case([series(3000), series(3300, metric="failed")], failed),
                 case([series(600), series(3000, pod="portal-db-2"), series(1200, metric="failed")]),
                 case([series(3000), ready(33)], wal), case([series(3000), ready(32)])]
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / "rules.yaml").write_text(yaml.safe_dump(spec))
            (root / "tests.yaml").write_text(yaml.safe_dump({"rule_files": ["rules.yaml"], "tests": tests}))
            subprocess.run(["promtool", "test", "rules", "tests.yaml"], cwd=root, check=True, timeout=60)

    def test_restore_runbook_allows_the_connections_of_the_ha_preset(self):
        # PostgreSQL pauses recovery for good when the WAL asks for more than the restored cluster allows.
        runbook = (ROOT / "docs/portal-database-backup.md").read_text()
        manifest, = (b for b in re.findall(r"(?ms)^   ```yaml\n(.*?)^   ```$", runbook) if "recovery:" in b)
        restored, = (d["spec"] for d in yaml.safe_load_all(textwrap.dedent(manifest)) if d["kind"] == "Cluster")
        preset = yaml.safe_load((CHART / "values-ha.yaml").read_text())["cnpg"]["parameters"]
        self.assertGreaterEqual(int(restored["postgresql"]["parameters"]["max_connections"]), int(preset["max_connections"]))

    def test_legacy_renders(self):
        def values(text):
            with tempfile.NamedTemporaryFile(mode="w", delete=False) as f:
                self.addCleanup(os.unlink, f.name)
                f.write(text)
            return "-f", f.name

        # Give Helm the published YAML, not a hand-maintained subset of its settings.
        def example(path, marker=""):
            blocks = re.findall(r"(?ms)^ *```yaml\n(.*?)^ *```$", path.read_text())
            block, = (b for b in blocks if marker in b)
            return values(block)

        client = ROOT / "web/client/src/docs/content"
        guide = client / "self-hosting"
        install = guide / "install.md"
        smtp = example(install, "smtp:")
        production = example(ROOT / "docs/quickstart.md", "schedulerEnabled:")
        app = test_durable_jobs.InstallerTests().template("app-proxcloud.yml.j2")[0]

        # Hash all bytes, including comments, whitespace, hooks and subcharts. Fix the two secrets
        # Bitnami otherwise generates at random. Helm 3 and 4 differ in their document separators.
        pg = ("--set", "postgresql.auth.postgresPassword=validation-only")
        quick = (*SECRETS, *pg, "-f", CHART / "values-quickstart.yaml", "--set", "keycloakConfigCli.adminPassword=validation-only")
        tags = ("--set", "api.image.tag=local,ui.image.tag=local,admin.image.tag=local")
        off = ("--set-string", "api.updateCheck=off")
        gateway = "api.csiGateway.enabled=true,api.csiGateway.service.loadBalancerIP=192.0.2.50"
        upgrade = ("--is-upgrade", "--set", "jobsMigration.producersStopped=true,jobsMigration.consumersStopped=true,"
                   "jobsMigration.drainedOrReconciled=true,jobsMigration.evidence=no-broker")
        cutover = (*upgrade, "--set", "jobsMigration.mode=cutover,jobsMigration.retentionPrepared=true")
        cases = {
            "defaults": SECRETS,
            "dev": (*pg, "-f", CHART / "values-dev.yaml"),
            "dev-overrides": (*pg, *SECRETS, "-f", CHART / "values-dev.yaml"),
            "quickstart": quick,
            "local-images": (*quick, "--set", "api.image.repository=proxcloud-api,api.image.tag=local,ui.image.repository=proxcloud-web,"
                             "ui.image.tag=local,admin.image.repository=proxcloud-admin,admin.image.tag=local"),
            "tags": (*SECRETS, *tags),
            "seed": (*SECRETS, "--set", "seed.billingConfiguration.baseCurrency=EUR"),
            "off": (*SECRETS, *off),
            "off-boolean": (*SECRETS, "--set", "api.updateCheck=false"),
            "log": (*SECRETS, "--set-string", "api.updateCheck=log"),
            "scaled": (*SECRETS, "--set", "api.replicas=3,ui.replicas=2,admin.replicas=2,cnpg.instances=3"),
            "operator": (*SECRETS, "--set", "cnpg.installOperator=true"),
            "ingress": (*SECRETS, "--set", "api.jobs.schedulerEnabled=true,api.ingress.enabled=true,api.ingress.host=api.example.org,"
                        "ui.ingress.enabled=true,ui.ingress.host=app.example.org,admin.ingress.enabled=true,admin.ingress.host=admin.example.org"),
            "maintenance": (*SECRETS, "--set", "api.jobs.maintenanceEnabled=false"),
            "certificates": (*SECRETS, "--set", "api.certificates.letsencrypt=true"),
            "workers": (*SECRETS, "--set", "api.jobs.workerConcurrency=16,api.jobs.pollInterval=100ms,api.jobs.leaseDuration=10m"),
            "existing": (*SECRETS, "--set", "api.existingSecret=old-api-secret"),
            "reader": (*SECRETS, "--set", "cnpg.instances=2,cnpg.statusReadReplica=true"),
            "external": (*SECRETS, "--set", "cnpg.enabled=false,externalPostgresql.existingSecret=primary,externalPostgresql.secretKey=writer,"
                         "externalPostgresql.readExistingSecret=replica,externalPostgresql.readSecretKey=reader"),
            "gateway-ip": (*SECRETS, "--set", gateway + ",api.csiGateway.allowedCIDRs[0]=192.0.2.16/28"),
            "gateway-port": (*SECRETS, "--set", gateway + ",api.csiGateway.port=9443"),
            "gateway-dns": (*SECRETS, "--set", gateway + ",api.csiGateway.url=https://gw.example.test:8443"),
            "cutover": (*SECRETS, *cutover),
            "retain-cr": (*SECRETS, *upgrade, "--set", "jobsMigration.mode=retain,rabbitmqCluster.enabled=true,rabbitmqCluster.name=old-broker,"
                          "rabbitmqCluster.retainedSpec.replicas=3,rabbitmqCluster.retainedSpec.image=rabbitmq:3-management,"
                          "rabbitmqCluster.retainedSpec.persistence.storage=20Gi,rabbitmqCluster.retainedSpec.rabbitmq.additionalConfig=cluster_partition_handling = pause_minority"),
            "retain-chart": (*SECRETS, *upgrade, "--set", "jobsMigration.mode=retain,rabbitmq.enabled=true,rabbitmq.auth.password=validation-only,"
                             "rabbitmq.auth.erlangCookie=validation-only"),
            "readme-ingress": (*quick, *example(CHART / "README.md", "keycloakx:")),
            "make-deploy": (*SECRETS, "--set", "api.image.tag=local"),
            "production": (*SECRETS, *production),
            "production-off": (*SECRETS, *production, *off),
            "installer": values(yaml.safe_dump(app["spec"]["source"]["helm"]["valuesObject"])),
            "microk8s": example(guide / "quickstart.md"),
            "self-hosting-smtp": smtp,
            "self-hosting-off": (*smtp, *off),
            "self-hosting-tags": (*smtp, *tags),
            "self-hosting-gateway": (*SECRETS, *example(install, "parentRefs:")),
            "self-hosting-external": (*SECRETS, *example(install, "externalPostgresql:")),
            "self-hosting-scale": (*SECRETS, *example(install, "replicas:")),
            "self-hosting-upgrade": (*smtp, *cutover),
            "backup": (*example(guide / "backup.md"), "--set", "postgresql.auth.password=validation-only"),
            "custom-ca": (*SECRETS, *example(guide / "custom-ca.md")),
            "identity": (*SECRETS, *example(client / "concepts/identity.md")),
            "issuers": (*SECRETS, *example(guide / "sso.md", "issuer:")),
            "sso": (*quick, *example(guide / "sso.md", "sso:")),
            "branding": (*quick, *example(ROOT / "web/admin/src/docs/content/platform-admin/settings/login-branding.md")),
            "migration-iso": (*SECRETS, *example(ROOT / "docs/cloud-integration.md", "migration-iso")),
            "migration-retain": (*SECRETS, "--is-upgrade", *example(ROOT / "docs/postgres-jobs-migration.md", "jobsMigration:")),
        }
        version = subprocess.check_output(["helm", "version", "--template", "{{.Version}}"], text=True)
        golden = CHART / "tests" / f"helm{version[1]}.golden.sha256"
        actual = "".join(f"{hashlib.sha256(render(*args)).hexdigest()}  {name}\n" for name, args in cases.items())
        # Baseline: 93cf37e97, with the Helm pins of test.yml and helm.yml. Review render changes
        # before regenerating with UPDATE_GOLDEN=1 python3 tests/test_render.py.
        if os.environ.get("UPDATE_GOLDEN") == "1":
            golden.write_text(actual)
        self.maxDiff = None
        self.assertEqual(golden.read_text(), actual, version)


if __name__ == "__main__":
    unittest.main()
