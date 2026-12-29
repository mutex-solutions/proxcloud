"""Run after helm dependency build. Requires PyYAML and Jinja2, no cluster."""
import hashlib
import os
from pathlib import Path
import re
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


def render(*args):
    return subprocess.check_output(["helm", "template", "regression", str(CHART), "-n", "pc-test", *args], timeout=120)


class PortalChart(unittest.TestCase):
    def test_preview(self):
        docs = list(yaml.safe_load_all(render(*SECRETS, "-f", CHART / "values-ha.yaml")))
        cluster, = (d["spec"] for d in docs if d["kind"] == "Cluster")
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
        configured = ("cnpg.backup.enabled=true,cnpg.backup.s3.destinationPath=s3://cnpg-backups/portal,"
                      "cnpg.backup.s3.credsSecret=backup-writer")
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
