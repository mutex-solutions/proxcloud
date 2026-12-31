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


def problem(release="v0.20.0", values=None, iso=None, vault=None, ha="off", build=False):
    pc = deepcopy(DEFAULTS)
    pc["portal_values"] = {} if values is None else values
    pc["customer_iso"].update(iso or {})
    pc["vault_continuity"].update(vault or {})
    pc["mgmt"]["ha"] = ha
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
                "extraEnv": [{"name": "PROXCLOUD_VAULT_METERING_ENABLED", "value": "true"},
                             {"name": "PROXCLOUD_VAULT_NATIVE_TLS_KEY", "value": "/etc/x/tls.key"},
                             {"name": "PROXCLOUD_BILLING_TOKEN", "valueFrom": {"secretKeyRef": {"name": "billing", "key": "token"}}}],
                "extraVolumes": [{"name": "metal-site", "secret": {"secretName": "proxcloud-metal-site"}}],
                "extraVolumeMounts": [{"name": "metal-site", "mountPath": "/etc/proxcloud/metal", "readOnly": True}],
                "vaultNative": {"enabled": True, "existingSecret": "vault-native", "allowedSources": ["192.0.2.7/32"]},
            },
            "keycloakConfigCli": {"vault": {"hosts": ["vault.example.org"], "existingSecret": "vault-oidc"}}}), "")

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
        self.refused(".api.vaultNative must be a mapping of", values={"api": {"vaultNative": {"enable": True}}})

    def test_a_secret_is_refused_and_never_repeated(self):
        for name, value in (("PROXCLOUD_VAULT_OIDC_CLIENT_SECRET", "hunter2"), ("PROXCLOUD_MAIL_SMTP_PASSWORD", "hunter2"),
                            ("PROXCLOUD_ENCRYPTION_DEFAULT_KEY", "hunter2"), ("HTTPS_PROXY", "http://proxy:hunter2@192.0.2.1:3128")):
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
            self.refused("v0.20.0 or later", release=release, values={"api": {"vaultNative": {"enabled": True}}})
        self.assertEqual(problem("v0.19.1", vault=CONTINUITY, build=True), "")
        self.assertEqual(problem("v0.19.1", values={"api": {"extraEnv": [{"name": "A", "value": "1"}]}}), "")
        self.assertEqual(problem("v0.20.0-rc.1", vault=CONTINUITY), "")


if __name__ == "__main__":
    unittest.main()
