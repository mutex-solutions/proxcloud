"""Offline portal templates only: no dependency fetch, cluster or actual TLS data."""
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

import yaml


CHART = Path(__file__).resolve().parents[1]
NATIVE = {"enabled": True, "existingSecret": "operator-native-identity", "allowedSources": ["192.0.2.42/32"]}


class PortalVaultNative(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        temp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(temp.cleanup)
        cls.chart = Path(temp.name) / "portal"
        cls.chart.mkdir()
        # Use the actual parent templates, helpers and values, not mock
        # manifests; database/IdP subcharts are unrelated to this contract.
        metadata = yaml.safe_load((CHART / "Chart.yaml").read_text())
        metadata.pop("dependencies")
        (cls.chart / "Chart.yaml").write_text(yaml.safe_dump(metadata))
        shutil.copy(CHART / "values.yaml", cls.chart)
        for rel in ("_helpers.tpl", "api/_ha.tpl", "api/configmap.yaml", "api/secret.yaml", "api/deployment.yaml",
                    "api/service.yaml", "api/ingress.yaml", "api/vault-native.yaml", "gateway/httproutes.yaml"):
            out = cls.chart / "templates" / rel
            out.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy(CHART / "templates" / rel, out)

    def render(self, native=None, error=False, root=None, **extra):
        api = {"existingSecret": "fixture-api", "ingress": {"enabled": True, "host": "api.invalid"}, **extra}
        if native is not None:
            api["vaultNative"] = native
        values = {"api": api, "gateway": {"enabled": True, "parentRefs": [{"name": "public"}], "hostnames": {"api": "api.invalid"}}, **(root or {})}
        p = subprocess.run(["helm", "template", "fix", str(self.chart), "-f", "-"], input=yaml.safe_dump(values),
                           capture_output=True, text=True, timeout=30)
        if error:
            self.assertNotEqual(p.returncode, 0)
            return
        self.assertEqual(p.returncode, 0, p.stderr)
        return {(d["kind"], d["metadata"]["name"]): d for d in yaml.safe_load_all(p.stdout) if d}

    def test_default_and_opt_in(self):
        off, on = self.render(), self.render(NATIVE)
        self.assertNotIn("vault-native", str(off))
        name = "fix-proxcloud-api"
        # The public API service/Ingress/HTTPRoute remain byte-for-byte
        # equivalent as data, even when public routing is enabled.
        for kind in ("Ingress", "HTTPRoute", "Service"):
            self.assertEqual(off[kind, name], on[kind, name])
        pod = on["Deployment", name]["spec"]["template"]["spec"]
        app, = pod["containers"]
        self.assertIn({"name":"vault-native", "containerPort":9446,"protocol":"TCP"}, app["ports"])
        self.assertEqual(pod["securityContext"]["fsGroup"], 10001)
        mount, = [m for m in app["volumeMounts"] if m["name"] == "vault-native-tls"]
        root = "/etc/proxcloud/vault-native"
        self.assertEqual(mount, {"name":"vault-native-tls", "mountPath":root,"readOnly":True})
        vol, = [v["secret"] for v in pod["volumes"] if v["name"] == "vault-native-tls"]
        self.assertEqual(vol, {"secretName":"operator-native-identity","optional":False,"defaultMode":0o440,
                               "items":[{"key":k,"path":k} for k in ("tls.crt","tls.key","edge-client-ca.crt")]})
        self.assertEqual({e["name"]: e["value"] for e in app["env"] if e["name"].startswith("PROXCLOUD_VAULT_NATIVE_")},
                         {"PROXCLOUD_VAULT_NATIVE_ADDR":":9446", "PROXCLOUD_VAULT_NATIVE_TLS_CERT":root+"/tls.crt",
                          "PROXCLOUD_VAULT_NATIVE_TLS_KEY":root+"/tls.key", "PROXCLOUD_VAULT_NATIVE_CLIENT_CA_FILE":root+"/edge-client-ca.crt"})
        svc=on["Service","fix-proxcloud-vault-native"]["spec"]
        self.assertEqual(svc, {"type":"ClusterIP","selector":on["Service",name]["spec"]["selector"],
                               "ports":[{"name":"vault-native","targetPort":"vault-native","port":9446,"protocol":"TCP"}]})
        rules = on["NetworkPolicy",name+"-vault-native"]["spec"]["ingress"]
        self.assertEqual([r for r in rules if any(p["port"]==9446 for p in r["ports"])],
                         [{"from":[{"ipBlock":{"cidr":"192.0.2.42/32"}}],"ports":[{"port":9446,"protocol":"TCP"}]}])
        self.assertFalse(any(k in ("Certificate","Secret") for k, _ in on))

    def test_sign_in_client(self):
        name = "fix-proxcloud-api"
        self.assertNotIn("VAULT_OIDC", str(self.render(NATIVE)))
        auth = {"auth": {"main": {"issuer": "https://id.invalid/realms/clients"}, "sso": {"enabled": True, "clientSecret": "fixture"}}}
        native = NATIVE | {"oidcSecret": "vault-oidc"}
        pod = self.render(native, root=auth)["Deployment", name]["spec"]["template"]["spec"]
        env = {e["name"]: e for e in pod["containers"][0]["env"]}
        self.assertEqual(env["PROXCLOUD_VAULT_OIDC_CLIENT_SECRET"]["valueFrom"], {"secretKeyRef": {"name": "vault-oidc", "key": "client-secret"}})
        self.assertNotIn("PROXCLOUD_VAULT_OIDC_CA_FILE", env)
        pod = self.render(native | {"oidcCASecret": "issuer-ca"}, root=auth)["Deployment", name]["spec"]["template"]["spec"]
        self.assertIn({"name": "PROXCLOUD_VAULT_OIDC_CA_FILE", "value": "/etc/proxcloud/vault-oidc/ca.crt"}, pod["containers"][0]["env"])
        self.assertIn({"name": "vault-oidc-ca", "mountPath": "/etc/proxcloud/vault-oidc", "readOnly": True}, pod["containers"][0]["volumeMounts"])
        self.assertIn({"name": "vault-oidc-ca", "secret": {"secretName": "issuer-ca", "defaultMode": 0o444, "items": [{"key": "ca.crt", "path": "ca.crt"}]}}, pod["volumes"])
        self.render(native, error=True)
        self.render(NATIVE | {"oidcCASecret": "issuer-ca"}, error=True, root=auth)

    def test_independent_continuity_mount_with_native_tls(self):
        name = "fix-proxcloud-api"
        off = self.render()["Deployment", name]["spec"]["template"]["spec"]
        self.assertNotIn("vault-continuity", str(off))
        root = "/var/lib/proxcloud/vault-continuity"
        path, domain = "/mnt/witness", "a" * 64
        opts = {"vaultContinuity": {"hostPath": path, "domain": domain},
                "nodeSelector": {"kubernetes.io/hostname": "portal-node"}, "image": {"tag": "v0.20.0"}}
        pod = self.render(NATIVE, **opts)["Deployment", name]["spec"]["template"]["spec"]
        init, = pod["initContainers"]
        app, = pod["containers"]
        mount = {"name": "vault-continuity", "mountPath": root}
        self.assertEqual(init["volumeMounts"], [mount])
        self.assertIn(mount, app["volumeMounts"])
        self.assertIn({"name": "vault-continuity", "hostPath": {"path": path, "type": "Directory"}}, pod["volumes"])
        self.assertEqual(init["securityContext"]["runAsUser"], 0)
        self.assertEqual(pod["securityContext"]["runAsUser"], 10001)
        self.assertEqual({e["name"]: e["value"] for e in app["env"] if "VAULT_CONTINUITY" in e["name"]},
                         {"PROXCLOUD_VAULT_CONTINUITY_DIR": root, "PROXCLOUD_VAULT_CONTINUITY_DOMAIN": domain})
        for tag in ("v0.20.0-rc.1", "v0.21.3", "dev-0123456"):
            self.render(**(opts | {"image": {"tag": tag}}))
        for invalid in ({"replicas": 2}, {"nodeSelector": {}}, {"image": {"tag": "v0.19.9"}}, {"image": {"tag": "0.19.0-rc.1"}},
                        {"extraEnv": [{"name": "PROXCLOUD_VAULT_CONTINUITY_DIR", "value": "/mnt/other"}]},
                        {"vaultContinuity": {"hostPath": path}}, {"vaultContinuity": {"hostPath": "/", "domain": domain}}):
            with self.subTest(invalid=invalid):
                self.render(error=True, **(opts | invalid))

    def test_iso_staging_keeps_its_private_modes(self):
        # A driver applies fsGroup to every PVC of the pod: 0700 becomes 02770 and 0600 becomes 0660, which staging refuses.
        pod = self.render(NATIVE, isoStaging={"existingClaim": "iso"})["Deployment", "fix-proxcloud-api"]["spec"]["template"]["spec"]
        self.assertEqual(pod["securityContext"], {"runAsNonRoot": True, "runAsUser": 10001, "seccompProfile": {"type": "RuntimeDefault"}})
        self.assertIn({"name": "iso-staging", "persistentVolumeClaim": {"claimName": "iso"}}, pod["volumes"])
        # The listener's key stays readable for the API's user without the group.
        vol, = [v["secret"] for v in pod["volumes"] if v["name"] == "vault-native-tls"]
        self.assertEqual(vol["defaultMode"], 0o444)

    def test_private_load_balancer(self):
        vip = "192.0.2.80"
        docs = self.render(NATIVE | {"loadBalancerIP": vip})
        svc = docs["Service", "fix-proxcloud-vault-native"]["spec"]
        self.assertEqual(svc["type"], "LoadBalancer")
        self.assertEqual(svc["loadBalancerIP"], vip)
        self.assertEqual(svc["externalTrafficPolicy"], "Local")
        self.assertFalse(svc["allocateLoadBalancerNodePorts"])
        self.assertEqual(svc["loadBalancerSourceRanges"], NATIVE["allowedSources"])
        self.assertEqual([p["port"] for p in svc["ports"]], [9446])
        unchanged = {"Ingress", "HTTPRoute", "NetworkPolicy"}
        self.assertEqual({k: v for k, v in docs.items() if k[0] in unchanged},
                         {k: v for k, v in self.render(NATIVE).items() if k[0] in unchanged})

    def test_refusals(self):
        for opts in ({"enabled":"false"}, {"existingSecret":""}, {"existingSecret":"fixture-api"}, {"allowedSources":[]},
                     {"allowedSources":["0.0.0.0/0"]}, {"allowedSources":["192.0.2.1/24"]},
                     {"allowedSources":["192.0.2.1/32"]*2}, {"allowedSources":["224.0.0.2/32"]}, {"serviceType":"LoadBalancer"},
                     {"loadBalancerIP":"192.0.2.2/32"}, {"loadBalancerIP":"127.0.0.1"}, {"loadBalancerIP":123}):
            with self.subTest(opts=opts): self.render(NATIVE | opts, error=True)
        for extra in ({"port":9446}, {"managementPort":9446}, {"strategy":{"type":"Recreate"}},
                      {"extraEnv":[{"name":"PROXCLOUD_VAULT_NATIVE_TLS_KEY", "value":"override"}]},
                      {"extraEnv":[{"name":"PROXCLOUD_VAULT_OIDC_CLIENT_SECRET", "value":"override"}]},
                      {"extraVolumeMounts":[{"name":"other","mountPath":"/etc/proxcloud"}]}):
            with self.subTest(extra=extra): self.render(NATIVE, error=True, **extra)


if __name__ == "__main__":
    unittest.main()
