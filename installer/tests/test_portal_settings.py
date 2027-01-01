#!/usr/bin/env python3
"""The portal settings of the inventory: what preflight refuses before stage 40 hands them to the chart.

Run with the installer venv: python installer/tests/test_portal_settings.py
"""
from copy import deepcopy
from pathlib import Path
import sys
import unittest

import yaml

INSTALLER = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(INSTALLER / "filter_plugins"))
import portal  # noqa: E402

DEFAULTS = yaml.safe_load((INSTALLER / "playbooks/group_vars/all/defaults.yml").read_text())["pc_defaults"]
DOMAIN = "ab" * 32
CONTINUITY = {"host_path": "/mnt/witness", "domain": DOMAIN, "node": "mgmt-1"}


NATIVE = {"enabled": True, "existingSecret": "vault-native", "allowedSources": ["192.0.2.7/32"]}
PLATFORM = {"name": "PROXCLOUD_PLATFORM_ENABLED", "value": "true"}
OIDC = {"hosts": ["vault.example.org"], "existingSecret": "vault-oidc"}


def problem(release="v0.20.0", values=None, iso=None, vault=None, ha="off", build=False, mode="allinone"):
    pc = deepcopy(DEFAULTS)
    pc["portal_values"] = {} if values is None else values
    pc["customer_iso"].update(iso or {})
    pc["vault_continuity"].update(vault or {})
    pc["mgmt"]["ha"] = ha
    pc["mode"] = mode
    pc["images"]["build"] = build
    return portal.portal_settings_problem(pc, release)


class PortalSettings(unittest.TestCase):
    def refused(self, says, **settings):
        with self.subTest(settings=settings):
            self.assertIn(says, problem(**settings))

    def test_defaults_and_complete_settings_pass(self):
        self.assertEqual(problem("v0.19.1"), "")
        self.assertEqual(problem(vault=CONTINUITY, iso={"staging_claim": "iso-staging"}, values={
            "api": {
                "extraEnv": [PLATFORM, {"name": "PROXCLOUD_VAULT_METERING_ENABLED", "value": "true"},
                             {"name": "PROXCLOUD_DB_MAX_CONNS", "value": "20"},
                             {"name": "PROXCLOUD_BILLING_TOKEN", "valueFrom": {"secretKeyRef": {"name": "billing", "key": "token"}}}],
                "extraVolumes": [{"name": "metal-site", "secret": {"secretName": "proxcloud-metal-site"}}],
                "extraVolumeMounts": [{"name": "metal-site", "mountPath": "/etc/proxcloud/metal", "readOnly": True}],
                "vaultNative": {"enabled": True, "existingSecret": "vault-native", "allowedSources": ["192.0.2.7/32"]},
            },
            "keycloakConfigCli": {"vault": {"hosts": ["vault.example.org"], "existingSecret": "vault-oidc"}}}), "")

    def test_documented_vault_listener_needs_managed_services(self):
        docs = (INSTALLER.parent / "docs/install.md").read_text().split("### More portal settings\n", 1)[1]
        values = yaml.safe_load(docs.split("```yaml\n", 1)[1].split("```", 1)[0])["proxcloud"]["portal_values"]
        self.assertEqual(problem(values=values), "")
        self.refused("needs PROXCLOUD_PLATFORM_ENABLED", values={"api": {"vaultNative": NATIVE}})
        values["api"]["extraEnv"] = [{**PLATFORM, "value": "false"}]
        self.refused("needs PROXCLOUD_PLATFORM_ENABLED", values=values)

    def test_monitoring_values(self):
        api = {"metrics": {"enabled": True, "existingSecret": "scrape-token", "tlsSecret": "scrape-tls"},
               "projectMetrics": {"enabled": True}, "tracing": {"endpoint": "https://collector.example.org", "headersSecret": "otel"}}
        self.assertEqual(problem(values={"api": api}), "")
        self.refused("v0.20.0 or later", values={"api": api}, release="v0.19.1")
        self.refused("existingSecret", values={"api": {"metrics": {"enabled": True}}})
        self.refused("tracing.endpoint", values={"api": {"tracing": {"caSecret": "collector-ca"}}})
        for name in ("PROXCLOUD_METRICS_ADDR", "PROXCLOUD_METRICS_TLS_KEY", "OTEL_EXPORTER_OTLP_HEADERS", "PROXCLOUD_PROJECT_METRICS_ENABLED"):
            self.refused("is set by", values={"api": {**api, "extraEnv": [{"name": name, "value": "x"}]}})
        for item in ({"tracing": {"endpoint": "https://collector.example.org?MARKER"}},
                     {"extraEnv": [{"name": "OTEL_EXPORTER_OTLP_HEADERS", "value": "MARKER"}]}):
            error = problem(values={"api": item})
            self.assertTrue(error)
            self.assertNotIn("MARKER", error)

    def test_every_allowed_value_is_one_of_the_chart(self):
        chart = yaml.safe_load((INSTALLER.parent / "deploy/charts/proxcloud/values.yaml").read_text())
        for section, keys in portal.PORTAL_VALUES.items():
            for key, fields in keys.items():
                self.assertIn(key, chart[section])
                if fields:
                    self.assertEqual(set(fields), set(chart[section][key]))

    def test_no_other_chart_value_passes(self):
        for values in ({"api": {"image": {"tag": "x"}}}, {"cnpg": {"instances": 1}}, {"api": {"vaultContinuity": {}}}, {"api": {"isoStaging": {}}}):
            self.refused("cannot be set here", values=values)
        self.refused("must be a mapping", values=[])
        for api in (None, "x"):
            self.refused(".api has a value that cannot be set here", values={"api": api})
        for native in ("x", True):
            self.refused(".api.vaultNative must be a mapping of", values={"api": {"vaultNative": native}})
        self.refused(".api.vaultNative must be a mapping of", values={"api": {"vaultNative": {"enable": True}}})

    def test_a_secret_is_refused_and_never_repeated(self):
        for name, value in (("PROXCLOUD_VAULT_OIDC_CLIENT_SECRET", "hunter2"), ("PROXCLOUD_MAIL_SMTP_PASSWORD", "hunter2"),
                            ("PROXCLOUD_BACKUP_ACCESS_KEY", "hunter2"), ("HTTPS_PROXY", "http://proxy:hunter2@192.0.2.1:3128")):
            values = {"api": {"extraEnv": [{"name": name, "value": value}]}}
            self.refused("valueFrom.secretKeyRef", values=values)
            self.assertNotIn("hunter2", problem(values=values))
        self.refused("name of an existing Secret", values={"api": {"vaultNative": {"oidcSecret": "Not a name"}}})

    def test_what_kubernetes_would_refuse_later(self):
        env = lambda *rows: {"api": {"extraEnv": list(rows)}}
        self.refused("quoted string", values=env({"name": "PROXCLOUD_METAL_A_ENABLED", "value": True}))
        self.refused("there twice", values=env({"name": "A", "value": "1"}, {"name": "A", "value": "2"}))
        self.refused("must be a list", values={"api": {"extraEnv": {"A": "1"}}})
        self.refused("not in extraVolumes", values={"api": {"extraVolumeMounts": [{"name": "gone", "mountPath": "/x"}]}})

    def test_what_the_chart_refuses_to_render(self):
        for change, says in (({"enabled": "true"}, "boolean"), ({"existingSecret": ""}, "existingSecret"),
                             ({"existingSecret": "proxcloud-secrets"}, "existingSecret"), ({"allowedSources": []}, "1 to 32"),
                             ({"allowedSources": ["192.0.2.0/24"]}, "/32"), ({"allowedSources": ["127.0.0.1/32"]}, "/32"),
                             ({"allowedSources": ["192.0.2.7/32"] * 2}, "different"), ({"loadBalancerIP": "vault"}, "IPv4"),
                             ({"loadBalancerIP": None}, "IPv4"), ({"oidcCASecret": "ca"}, "needs oidcSecret")):
            self.refused(says, values={"api": {"vaultNative": {**NATIVE, **change}}})
        self.assertEqual(problem(values={"api": {"vaultNative": {"enabled": False}}}), "")
        self.refused("TLS files", values={"api": {"vaultNative": NATIVE, "extraVolumes": [{"name": "x"}],
                                                  "extraVolumeMounts": [{"name": "x", "mountPath": "/etc/proxcloud"}]}})
        for change, says in (({"hosts": ["Vault.Example.org"]}, "lower case"), ({"hosts": "vault.example.org"}, "lower case"),
                             ({"existingSecret": ""}, "needs existingSecret")):
            self.refused(says, values={"keycloakConfigCli": {"vault": {**OIDC, **change}}})

    def test_extra_env_cannot_name_what_is_already_set(self):
        env = lambda name: {"api": {"extraEnv": [{"name": name, "value": "x"}]}}
        for name, settings in (("PROXCLOUD_SELF_BASE_URL", {}), ("PROXCLOUD_DB_URL", {}), ("AUTH_MAIN_OAUTH2_CLIENT_ID", {}),
                               ("PROXCLOUD_UPLOAD_RESUMABLE", {"iso": {"staging_claim": "iso"}}),
                               ("PROXCLOUD_CSI_GATEWAY_URL", {"mode": "split"}),
                               ("PROXCLOUD_VAULT_CONTINUITY_DIR", {"vault": CONTINUITY})):
            self.refused(name + " is set by", values=env(name), **settings)
        # Without the setting that makes the chart write it, the name is free.
        for name in ("PROXCLOUD_UPLOAD_RESUMABLE", "PROXCLOUD_CSI_GATEWAY_URL", "PROXCLOUD_JOBS_SCHEDULER_ENABLED"):
            self.assertEqual(problem(values=env(name)), "")

    def test_the_application_counts_only_when_argo_cd_applied_it(self):
        deploy = {"kind": "Deployment", "name": "proxcloud-api", "status": "Synced"}
        other = {"kind": "StatefulSet", "name": "proxcloud-keycloak", "status": "OutOfSync"}
        app = lambda resources=(deploy, other), conditions=(), annotations={}: {
            "metadata": {"annotations": annotations},
            "status": {"resources": list(resources), "conditions": list(conditions)}}
        says = portal.portal_application_problem
        self.assertEqual(says(app()), "")
        self.assertIn("not compared", says(app(annotations={"argocd.argoproj.io/refresh": "normal"})))
        self.assertIn("boom", says(app(conditions=[{"type": "ComparisonError", "message": "boom"}])))
        failed = app([{**deploy, "status": "OutOfSync"}], [{"type": "SyncError", "message": "refused"}])
        self.assertIn("refused", says(failed))
        self.assertIn("not applied", says({}))

    def test_iso_staging(self):
        self.refused("PersistentVolumeClaim", iso={"staging_claim": "Bad Name"})
        for path in ("", "/iso", "../iso", "a/../../b", "a//b"):
            self.refused("relative directory", iso={"staging_claim": "iso", "staging_sub_path": path})
        self.refused("staging_shared: true", iso={"staging_claim": "iso"}, ha="on")
        self.assertEqual(problem(iso={"staging_claim": "iso", "staging_shared": True}, ha="on"), "")

    def test_vault_continuity_is_complete_and_on_one_api(self):
        for key in CONTINUITY:
            self.refused(key, vault={**CONTINUITY, key: ""})
        for path in ("mnt/x", "/", "//mnt", "/mnt/", "/mnt/../x"):
            self.refused("host_path", vault={**CONTINUITY, "host_path": path})
        self.refused("mgmt.ha", vault=CONTINUITY, ha=True)

    def test_an_older_chart_would_ignore_them(self):
        for release in ("v0.19.1", ""):
            self.refused("v0.20.0 or later", release=release, vault=CONTINUITY)
            self.refused("v0.20.0 or later", release=release, iso={"staging_claim": "iso"})
            self.refused("v0.20.0 or later", release=release, values={"api": {"vaultNative": NATIVE, "extraEnv": [PLATFORM]}})
        self.assertEqual(problem("v0.19.1", vault=CONTINUITY, build=True), "")
        self.assertEqual(problem("v0.19.1", values={"api": {"extraEnv": [{"name": "A", "value": "1"}]}}), "")
        self.assertEqual(problem("v0.20.0-rc.1", vault=CONTINUITY), "")


if __name__ == "__main__":
    unittest.main()
