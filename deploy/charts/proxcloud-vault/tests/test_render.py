"""Offline contracts: Helm and PyYAML. Optional HAProxy config parse, no listeners."""

import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import unittest

import yaml


CHART = Path(__file__).resolve().parents[1]
EXAMPLE = yaml.safe_load((CHART / "examples/values-enabled.yaml").read_text())
HAPROXY = os.getenv("HAPROXY") or shutil.which("haproxy")
NATIVE = {"enabled": True, "publicAddress": "192.0.2.15", "portalAddress": "192.0.2.17",
          "portalHost": "portal.example.invalid", "tlsSecret": "vault-native-tls-1"}


def helm(values, namespace="vault", lint=False, chart=CHART):
    args = ["lint", "--strict"] if lint else ["template", "vault"]
    return subprocess.run(["helm", *args, str(chart), "-n", namespace, "-f", "-"],
                          input=yaml.safe_dump(values), capture_output=True, text=True)


def render(chart=CHART, **changes):
    result = helm(EXAMPLE | changes, chart=chart)
    if result.returncode:
        raise AssertionError(result.stderr)
    return {(d["kind"], d["metadata"]["name"]): d for d in yaml.safe_load_all(result.stdout)}


class VaultChart(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.docs = render()
        cls.name = "bao-" + EXAMPLE["installationID"]
        cls.edge = cls.name + "-edge"
        cls.sts = cls.docs["StatefulSet", cls.name]["spec"]
        cls.deploy = cls.docs["Deployment", cls.edge]["spec"]
        cls.server = cls.sts["template"]["spec"]
        cls.proxy = cls.deploy["template"]["spec"]
        cls.cfg = cls.docs["ConfigMap", cls.edge]["data"]["haproxy.cfg"]

    def test_disabled_and_invalid(self):
        for v in ({}, EXAMPLE | {"enabled": False}):
            result = helm(v, "default")
            self.assertEqual((result.returncode, result.stdout.strip()), (0, ""), result.stderr)
        for v in ({}, EXAMPLE):
            result = helm(v, lint=True)
            self.assertEqual(result.returncode, 0, result.stderr)
        self.assertNotEqual(helm(EXAMPLE, "default").returncode, 0)
        self.assertNotEqual(helm({"enabled": True}).returncode, 0)
        for changes in ({"replicas": 3}, {"sealKey": "not-accepted"}, {"image": "unpinned"},
                        {"storageClass": ""}, {"sizeGiB": 1}, {"address": "999.9.9.9"},
                        {"privateHost": "host.invalid\nbind :443"}, {"portalSources": []},
                        {"portalSources": ["0.0.0.0/0"]}, {"portalSources": ["192.0.2.999/32"]},
                        {"sealID": "../foo"}, {"installationID": "other"}, {"dataSlot": -1}, {"dataSlot": "1"}):
            with self.subTest(changes=changes):
                self.assertNotEqual(helm(EXAMPLE | changes).returncode, 0)

    def test_pinned_hardened_pods(self):
        self.assertEqual(len(self.docs), 8)
        self.assertFalse(any(kind == "Secret" for kind, _ in self.docs))
        for workload, pod in [(self.sts, self.server), (self.deploy, self.proxy)]:
            self.assertEqual(workload["replicas"], 1)
            self.assertFalse(pod["automountServiceAccountToken"])
            self.assertFalse(pod["enableServiceLinks"])
            self.assertTrue(pod["securityContext"]["runAsNonRoot"])
            self.assertEqual(pod["nodeSelector"], {"node-restriction.kubernetes.io/proxcloud-node-group": "system"})
            container, = pod["containers"]
            self.assertEqual(container.get("env"), [{"name": "TMPDIR", "value": "/data"}] if pod is self.server else None)
            self.assertRegex(container["image"], r"@sha256:[0-9a-f]{64}$")
            self.assertEqual(container["securityContext"], {
                "allowPrivilegeEscalation": False, "readOnlyRootFilesystem": True, "capabilities": {"drop": ["ALL"]}})
            for mount in container["volumeMounts"]:
                if mount["name"] != "raft":
                    self.assertTrue(mount["readOnly"])
        self.assertEqual(self.server["containers"][0]["image"],
                         "docker.io/openbao/openbao-distroless@sha256:65b3fe3e99e74da3238188eaa55699508d981197ac9906d3c7910a257a6512ee")
        self.assertEqual(self.proxy["containers"][0]["image"],
                         yaml.safe_load((CHART.parent / "proxcloud-services-gateway/values.yaml").read_text())["image"])

    def test_retention_and_server_identity(self):
        self.assertEqual(self.sts["updateStrategy"], {"type": "OnDelete"})
        self.assertEqual(self.sts["persistentVolumeClaimRetentionPolicy"], {"whenDeleted": "Retain", "whenScaled": "Retain"})
        claim, = self.sts["volumeClaimTemplates"]
        self.assertEqual(claim["spec"]["accessModes"], ["ReadWriteOnce"])
        self.assertEqual(claim["metadata"]["labels"], self.sts["selector"]["matchLabels"])
        self.assertEqual(claim["metadata"]["annotations"]["helm.sh/resource-policy"], "keep")
        self.assertEqual(claim["spec"]["resources"]["requests"]["storage"], "16Gi")
        conf = json.loads(self.docs["ConfigMap", self.name]["data"]["server.json"])
        self.assertEqual(conf["storage"], {"raft": {"node_id": self.name + "-0", "path": "/data"}})
        self.assertEqual(conf["seal"], [{"static": {"current_key_id": EXAMPLE["sealID"], "current_key": "file:///seal/current.key"}}])
        self.assertFalse(conf["ui"])
        # OpenBao cuts a login to 32 days without it. The portal offers up to 365.
        self.assertEqual(conf["max_lease_ttl"], "8760h")
        # OpenBao reads "options" as a third block label, and does not start, when it is the only field.
        self.assertEqual(conf["audit"], [{"file": {"to-stdout": {"description": "container log", "options": {"file_path": "stdout", "log_raw": "false"}}}}])
        self.assertEqual(self.docs["Service", self.name]["spec"]["clusterIP"], "None")
        self.assertEqual(self.sts["serviceName"], self.name)
        self.assertIn(f"verifyhost {self.name}-0.{self.name}.vault.svc ", self.cfg)

    def test_data_slot_selects_another_disk(self):
        first = self.docs["StatefulSet", self.name]
        self.assertEqual(render(dataSlot=0), self.docs)
        for slot, name in ((0, "raft"), (2, "raft-r2"), (12345678, "raft-r12345678")):
            docs = render(dataSlot=slot)
            spec = docs["StatefulSet", self.name]["spec"]
            claim, = spec["volumeClaimTemplates"]
            self.assertEqual(claim["metadata"]["name"], name)
            mounts = {m["mountPath"]: m["name"] for m in spec["template"]["spec"]["containers"][0]["volumeMounts"]}
            self.assertEqual(mounts["/data"], name)
            claim["metadata"]["name"] = "raft"
            next(m for m in spec["template"]["spec"]["containers"][0]["volumeMounts"] if m["mountPath"] == "/data")["name"] = "raft"
            self.assertEqual(docs["StatefulSet", self.name], first)

    def test_init_material_is_only_a_bootstrap_mount(self):
        self.assertNotIn("bootstrap", str(self.docs))
        first = render(bootstrap=True)
        pod = first["StatefulSet", self.name]["spec"]["template"]["spec"]
        self.assertIn("-config=/bootstrap/initialize.json", pod["containers"][0]["command"])
        self.assertEqual(pod["volumes"][-1]["secret"]["secretName"], self.name + "-bootstrap")
        self.assertEqual(first["Deployment", self.edge]["spec"], self.deploy)
        self.assertNotIn("seal", str(self.proxy))
        self.assertNotIn("initialize.json", str(first["ConfigMap", self.name]))

    def test_only_private_listener_and_bounded_network(self):
        svc = self.docs["Service", self.edge]["spec"]
        self.assertEqual(svc["ports"], [{"name": "private", "port": 9445, "targetPort": "private"}])
        self.assertEqual(svc["externalTrafficPolicy"], "Local")
        self.assertFalse(svc["allocateLoadBalancerNodePorts"])
        self.assertEqual(svc["loadBalancerSourceRanges"], EXAMPLE["portalSources"])
        edge = self.docs["CiliumNetworkPolicy", self.edge]["spec"]
        server = self.docs["CiliumNetworkPolicy", self.name]["spec"]
        self.assertEqual(edge["ingress"][0]["fromCIDR"], EXAMPLE["portalSources"])
        self.assertEqual(server["egress"], [edge["egress"][1]])
        self.assertEqual(server["egress"][0]["toEndpoints"][0]["matchLabels"]["k8s:k8s-app"], "kube-dns")
        self.assertEqual(server["ingress"], [{"fromEndpoints": [self.deploy["selector"]],
                                              "toPorts": [{"ports": [{"port": "8200", "protocol": "TCP"}]}]}])
        self.assertEqual(edge["egress"][0]["toEndpoints"], [self.sts["selector"]])
        self.assertEqual([row["toPorts"][0]["ports"][0]["port"] for row in edge["egress"]], ["8200", "53"])
        self.assertIn("ca-file /tls/client-ca.crt verify required", self.cfg)
        self.assertIn("http-check expect status 200", self.cfg)
        self.assertIn("acl health url -m str /v1/sys/health\n", self.cfg)
        self.assertIn("str(health) if root_scope health { method GET }", self.cfg)
        self.assertIn("if health { req.fhdr_cnt(X-Vault-Token) gt 0 }", self.cfg)
        self.assertIn("acl snapshot url -m str /v1/sys/storage/raft/snapshot\n", self.cfg)
        self.assertNotIn("snapshot-force", self.cfg)
        self.assertIn("str(membership) if root_scope membership { method GET }\n", self.cfg)
        self.assertIn("acl control_kv url -m str /v1/pc-vault-control-kv/data/canary?version=1\n", self.cfg)
        self.assertIn("acl control_transit url -m str /v1/pc-vault-control-transit/encrypt/canary /v1/pc-vault-control-transit/decrypt/canary\n", self.cfg)
        self.assertIn("str(recovery-control) if root_scope control_kv { method GET }\n", self.cfg)
        self.assertIn("str(recovery-control) if root_scope control_transit { method POST }\n", self.cfg)
        self.assertIn("str(recovery-login) if root_scope service_ids { method GET }\n", self.cfg)
        self.assertIn("str(recovery-login) if root_scope service_rotate { method POST }\n", self.cfg)
        self.assertEqual(self.cfg.count("acl membership "), 1)
        self.assertIn("acl step_down url -m str /v1/sys/step-down\n", self.cfg)
        self.assertEqual(re.findall(r".*step_down \{.*", self.cfg), ["  http-request set-var(txn.route) str(step-down) if root_scope step_down { method POST }"])
        self.assertEqual(set(re.findall(r"/v1/sys/storage\S*", self.cfg)), {
            "/v1/sys/storage/raft/snapshot", "/v1/sys/storage/raft/configuration", "/v1/sys/storage/raft/autopilot/state"})
        self.assertIn("str(snapshot) if root_scope snapshot { method GET }", self.cfg)
        self.assertIn("str(restore) if root_scope snapshot { method POST }", self.cfg)
        self.assertIn("if snapshot { req.hdr_val(content-length) gt 17179869184 }", self.cfg)
        self.assertIn("http-request return status 404 unless { url_beg /v1/ }", self.cfg)
        self.assertIn("http-request return status 404 if { var(txn.route) -m str refused }", self.cfg)
        self.assertEqual(re.findall(r"log-format (.*)", self.cfg), ["'{\"route\":\"%[var(txn.route)]\",\"status\":%ST}'"])

    def test_private_route_shapes(self):
        allowed = dict(re.findall(r"acl (\w+) url_reg (.+)", self.cfg))
        self.assertEqual(set(allowed), {"namespaces", "engine", "kv", "kv_history", "kv_metadata", "kv_visibility", "kv_destroy", "nested_inventory", "key", "key_action", "operation", "scope_policy", "scope_role", "scope_issue", "app_config", "app_id", "app_credential", "service_ids", "service_rotate", "signin_callback"})
        self.assertIn("if child_scope child_name role_login { method POST }", self.cfg)
        self.assertIn("if child_scope child_name app_credential { method POST }", self.cfg)
        base = "/v1/auth/approle/role/pc-app-" + "a" * 24
        self.assertRegex(base + "/secret-id-accessor/destroy", allowed["app_credential"])
        self.assertNotRegex(base + "/custom-secret-id", allowed["app_credential"])
        # A restored voter gets new service logins, never another break-glass or recovery one.
        for role in ("provisioner", "evidence", "snapshot-reader"):
            base = "/v1/auth/approle/role/pc-vault-" + role
            self.assertRegex(base + "/secret-id?list=true", allowed["service_ids"])
            for path in ("/custom-secret-id", "/secret-id/lookup", "/secret-id-accessor/destroy"):
                self.assertRegex(base + path, allowed["service_rotate"])
        for uri in (base, base + "/role-id", base + "/secret-id", base.replace("snapshot-reader", "break-glass") + "/custom-secret-id",
                    base.replace("snapshot-reader", "recovery") + "/custom-secret-id"):
            self.assertFalse(any(re.fullmatch(pattern, uri) for pattern in allowed.values()))
        self.assertIn("if root_scope role_login { method POST }", self.cfg)
        self.assertIn("if role_login { req.fhdr_cnt(X-Vault-Token) gt 0 }", self.cfg)
        self.assertIn("if child_scope child_name scope_issue { method POST }", self.cfg)
        self.assertIn("acl empty_inventory url -m str /v1/secret/metadata?list=true /v1/transit/keys?list=true\n", self.cfg)
        self.assertIn("if child_scope child_name empty_inventory { method GET }", self.cfg)
        self.assertIn("if child_scope child_name nested_inventory { method GET }", self.cfg)
        for name in ("pc-kv-cli-read", "pc-kv-cli-write", "pc-kv-read", "pc-kv-write", "pc-kv-restore", "pc-kv-admin", "pc-transit-read", "pc-transit-write", "pc-transit-admin", "pc-transit-manage"):
            self.assertRegex("/v1/auth/token/create/" + name, allowed["scope_issue"])
        self.assertNotRegex("/v1/auth/token/create/root", allowed["scope_issue"])
        self.assertNotRegex("/v1/auth/token/create/pc-kv-cli-admin", allowed["scope_issue"])
        self.assertIn("if child_scope child_name kv_metadata { method GET }", self.cfg)
        self.assertIn("str(metadata-stamp) if child_scope child_name kv_metadata { method POST }", self.cfg)
        self.assertIn("str(metadata-forget) if child_scope child_name kv_metadata { method DELETE }", self.cfg)
        self.assertIn("str(destroy) if child_scope child_name kv_destroy { method POST }", self.cfg)
        self.assertIn("if child_scope child_name kv_visibility { method POST }", self.cfg)
        self.assertIn("if child_scope child_name key { method GET POST DELETE }", self.cfg)
        self.assertIn("if root_scope namespaces { method GET POST DELETE }", self.cfg)
        self.assertIn("if child_scope child_name key_action { method POST }", self.cfg)
        for action in ("rotate", "config"):
            self.assertRegex("/v1/transit/keys/demo/" + action, allowed["key_action"])
        for uri in ("/ui/", "/v1/sys/init", "/v1/secret/data/../other", "/v1/secret/data/x%2Fy",
                    "/v1/secret/data/a?version=1&version=2", "/v1/transit/keys/demo/trim", "/v1/transit/export/x",
                    "/v1/transit/keys/demo/config?x=y", "/v1/transit/keys/demo/backup",
                    "/v1/secret/metadata/shop?list=false", "/v1/secret/metadata/" + "a/" * 7 + "b?list=true"):
            self.assertFalse(any(re.fullmatch(pattern, uri) for pattern in allowed.values()))
        for uri in ("/v1/secret/data/shop/db?version=5", "/v1/sys/mounts/secret", "/v1/transit/encrypt/demo",
                    "/v1/secret/metadata/shop/db", "/v1/secret/delete/shop/db", "/v1/secret/undelete/shop/db",
                    "/v1/secret/metadata/shop/db?list=true", "/v1/secret/destroy/shop/db",
                    "/v1/sys/namespaces/p-" + "a" * 24 + "-" + "b" * 24):
            self.assertEqual(sum(bool(re.fullmatch(pattern, uri)) for pattern in allowed.values()), 1)

    def test_sign_in_routes_and_issuer_egress(self):
        for line in ("acl signin_config url -m str /v1/auth/oidc/config\n",
                     "acl signin_role url -m str /v1/auth/oidc/role/reader /v1/auth/oidc/role/writer\n",
                     "acl signin_start url -m str /v1/auth/oidc/oidc/auth_url\n",
                     "acl app_enable url -m str /v1/sys/auth/approle /v1/sys/auth/oidc\n",
                     "str(signin-config) if child_scope child_name signin_config { method GET POST }\n",
                     "str(signin-role) if child_scope child_name signin_role { method GET POST DELETE }\n",
                     "str(signin-start) if child_scope child_name signin_start { method POST }\n",
                     "str(signin-callback) if child_scope child_name signin_callback { method GET }\n",
                     "deny deny_status 400 if signin_start { req.fhdr_cnt(X-Vault-Token) gt 0 }\n",
                     "deny deny_status 400 if signin_callback { req.fhdr_cnt(X-Vault-Token) gt 0 }\n"):
            self.assertIn(line, self.cfg)
        callback, = re.findall(r"acl signin_callback url_reg (.+)", self.cfg)
        self.assertRegex("/v1/auth/oidc/oidc/callback?client_nonce=n-_~&code=a.b%2Fc&state=st_x%2Cns%3Dp", callback)
        for query in ("", "?", "?code=a b", "?code=a#b", "?code=a/../b"):
            self.assertNotRegex("/v1/auth/oidc/oidc/callback" + query, callback)

        def egress(**native):
            docs = render(native=NATIVE | native)
            self.assertEqual(docs["ConfigMap", self.edge], self.docs["ConfigMap", self.edge])
            return docs["CiliumNetworkPolicy", self.name]["spec"]["egress"]
        off = self.docs["CiliumNetworkPolicy", self.name]["spec"]["egress"]
        self.assertEqual(egress(), off)
        self.assertEqual(render(native={"signInOrigin": "https://id.example.invalid"}), self.docs)
        for origin, to, port in (("https://id.example.invalid", {"toFQDNs": [{"matchName": "id.example.invalid"}]}, "443"),
                                 ("https://id.example.invalid:8443", {"toFQDNs": [{"matchName": "id.example.invalid"}]}, "8443"),
                                 ("https://192.0.2.8", {"toCIDR": ["192.0.2.8/32"]}, "443")):
            dns, issuer = egress(signInOrigin=origin)
            self.assertEqual(dns["toPorts"][0].pop("rules"), {"dns": [{"matchPattern": "*"}]})
            self.assertEqual([dns], off)
            self.assertEqual(issuer, to | {"toPorts": [{"ports": [{"port": port, "protocol": "TCP"}]}]})
        for origin in ("http://id.example.invalid", "https://*.example.invalid", "https://id.example.invalid/realms/x", "https://id.example.invalid:8443,x"):
            self.assertNotEqual(helm(EXAMPLE | {"native": NATIVE | {"signInOrigin": origin}}).returncode, 0)

    def test_native_portal_only_edge(self):
        native = NATIVE
        docs = render(native=native)
        name = self.name + "-native"
        def volumes(objects):
            return {v["name"]: v for v in objects["Deployment", name]["spec"]["template"]["spec"]["volumes"]}

        vols = volumes(docs)
        cfg_name = vols["config"]["configMap"]["name"]
        cm = docs["ConfigMap", cfg_name]
        cfg = cm["data"]["haproxy.cfg"]
        self.assertTrue(cfg.endswith("\n") and not cfg.endswith("\n\n"))
        self.assertIn("  maxconn 256\n", cfg)
        self.assertIn("  stick-table type ip size 100k expire 30s store conn_cur\n"
                      "  tcp-request connection track-sc0 src\n"
                      "  tcp-request connection reject if { sc_conn_cur(0) gt 64 }\n", cfg)
        self.assertEqual(docs["Service", name]["spec"]["externalTrafficPolicy"], "Local")
        self.assertEqual(cfg_name, name + "-" + hashlib.sha256(cfg.encode()).hexdigest()[:32])
        self.assertTrue(cm["immutable"])
        self.assertEqual(vols["tls"]["secret"]["secretName"], native["tlsSecret"])
        self.assertEqual({i["key"] for i in vols["tls"]["secret"]["items"]}, {"public.pem", "edge-client.pem", "portal-ca.crt"})
        self.assertNotIn(("Service", name), self.docs)
        self.assertEqual(docs["ConfigMap", self.edge], self.docs["ConfigMap", self.edge])
        self.assertEqual(len(re.findall(r"^  server ", cfg, re.M)), 1)
        self.assertIn("server portal 192.0.2.17:9446 ssl", cfg)
        self.assertIn("verify required verifyhost portal.example.invalid", cfg)
        self.assertNotIn(":8200", cfg)
        self.assertNotIn(":9445", cfg)
        self.assertEqual(re.findall(r"\S+/ui/\S{0,13}", cfg), ["^/v1/sys/internal/ui/mounts/secret"])  # no browser UI
        self.assertNotIn("%HP", cfg)
        spec = docs["Service", name]["spec"]
        self.assertEqual(spec["ports"], [{"name":"https", "port":443, "targetPort":"public"}])
        self.assertFalse(spec["allocateLoadBalancerNodePorts"])
        self.assertNotEqual(spec["selector"], self.docs["Service", self.edge]["spec"]["selector"])
        self.assertEqual(docs["CiliumNetworkPolicy",name]["spec"]["egress"], [{"toCIDR":["192.0.2.17/32"],"toPorts":[{"ports":[{"port":"9446","protocol":"TCP"}]}]}])
        updated = render(native=native | {"portalAddress": "192.0.2.19", "tlsSecret": "vault-native-tls-2"})
        new_vols = volumes(updated)
        self.assertNotEqual(new_vols["config"]["configMap"]["name"], cfg_name)
        self.assertEqual(new_vols["tls"]["secret"]["secretName"], "vault-native-tls-2")

        for changes in ({"bootstrap": True}, {"replicas": 3, "haStage": "seed"}, {"replicas": 3, "haStage": "join-one"},
                        {"native": native | {"tlsSecret": ""}}, {"native": native | {"publicAddress": EXAMPLE["address"]}}):
            with self.subTest(changes=changes):
                self.assertNotEqual(helm(EXAMPLE | {"native": native} | changes).returncode, 0)
        self.assertIn(("Service", name), render(native=native, replicas=3, haStage="complete"))

    def test_browser_console(self):
        self.assertEqual(render(ui={"enabled": False}), self.docs)
        self.assertNotEqual(helm(EXAMPLE | {"ui": {"enabled": "yes"}}).returncode, 0)
        off, on = render(native=NATIVE), render(native=NATIVE, ui={"enabled": True})

        def native(docs):
            return next(d["data"]["haproxy.cfg"] for (kind, name), d in docs.items()
                        if kind == "ConfigMap" and name.startswith(self.name + "-native-"))
        conf = json.loads(on["ConfigMap", self.name]["data"]["server.json"])
        self.assertIs(conf.pop("ui"), True)
        self.assertEqual(conf | {"ui": False}, json.loads(off["ConfigMap", self.name]["data"]["server.json"]))
        # The voter reads it at its start only, so the new template asks for a restart.
        self.assertNotEqual(on["StatefulSet", self.name], off["StatefulSet", self.name])

        def added(before, after):
            return [line.strip() for line in after.splitlines() if line not in before.splitlines()]
        private = on["ConfigMap", self.edge]["data"]["haproxy.cfg"]
        self.assertEqual([line for line in added(self.cfg, private) if "acl ui " not in line], [
            "http-request return status 404 unless { url_beg /v1/ } or ui { method GET }",
            "http-request deny deny_status 400 if ui { req.fhdr_cnt(X-Vault-Token) gt 0 }",
            "http-request deny deny_status 400 if ui { req.hdr_val(content-length) gt 0 }",
            "http-request deny deny_status 400 unless ui or health or role_login or signin_start or signin_callback or { req.fhdr_cnt(X-Vault-Token) eq 1 }",
            "http-request set-var(txn.route) str(ui) if root_scope ui { method GET }"])
        asset, = re.findall(r"acl ui url_reg (.+)", private)
        for uri in ("/ui/", "/ui/favicon.svg", "/ui/assets/vault-0a1b.js", "/ui/eco/key.svg"):
            self.assertRegex(uri, asset)
        for uri in ("/ui", "/ui//", "/ui/../v1/sys/health", "/ui/.well", "/ui/a%2Fb", "/ui/?code=a", "/v1/ui/", "/uix"):
            self.assertNotRegex(uri, asset)
        cfg = native(on)
        routes = re.findall(r"str\((\S+)\)", "\n".join(added(native(off), cfg)))
        self.assertEqual(routes, ["ui", "ui-health", "ui-seal", "ui-mounts", "list"])
        self.assertIn("  http-request del-header Cookie\n", cfg)
        self.assertEqual(len(re.findall(r"^  server ", cfg, re.M)), 1)  # still only the portal
        # Every other request still needs exactly one namespace.
        self.assertIn("deny_status 400 unless ui or ui_health or ui_seal or { req.fhdr_cnt(X-Vault-Namespace) eq 1 }", cfg)

    def test_native_rejects_reserved_bundle_names(self):
        for suffix in ("-edge-tls", "-tls", "-seal-generation-1", "-bootstrap", "-ha-edge-tls", "-ha-tls",
                       "-peer-1-ha-tls", "-peer-2-ha-tls", "-ha-seal-generation-1", "-ha-bootstrap"):
            with self.subTest(suffix=suffix):
                result = helm(EXAMPLE | {"native": NATIVE | {"tlsSecret": self.name + suffix}})
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("native.tlsSecret is reserved", result.stderr)

    @unittest.skipUnless(HAPROXY and hasattr(os, "memfd_create") and shutil.which("openssl"), "optional local HAProxy parser")
    def test_haproxy_syntax(self):
        # Keep a throwaway self-signed test identity in anonymous memory only.
        fd = os.memfd_create("unit-test")
        try:
            test_cert = subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                                        "-subj", "/CN=" + EXAMPLE["privateHost"], "-keyout", "-", "-out", "-"],
                                       capture_output=True, check=True)
            os.write(fd, test_cert.stdout)
            path = f"/proc/self/fd/{fd}"
            for edge, cfg in ((name, d["data"]["haproxy.cfg"]) for ui in (False, True)
                              for (_, name), d in render(native=NATIVE, ui={"enabled": ui}).items() if "haproxy.cfg" in d.get("data", {})):
                with self.subTest(edge=edge):
                    config = re.sub(r"/tls/[a-z-]+\.(?:pem|crt)", path, cfg)
                    result = subprocess.run([HAPROXY, "-c", "-f", "/dev/stdin"], input=config.encode(),
                                            pass_fds=(fd,), capture_output=True)
                    self.assertEqual(result.returncode, 0, result.stderr.decode())
        finally:
            os.close(fd)


if __name__ == "__main__":
    unittest.main()
