"""Offline structure checks; no containers, daemon, cluster, or credentials."""
import ast
import configparser
from ipaddress import ip_address, ip_network
import json
import os
from pathlib import Path
import subprocess
import unittest
from unittest.mock import patch

import yaml


ROOT = Path(__file__).resolve().parents[2]
TESTS = Path(__file__).resolve().parent
CHART = 'deploy/charts/proxcloud-ironic'
COMPOSE = 'deploy/compose/compose.ironic.yaml'
FIXTURE = str(TESTS / 'fixtures/ironic-fake-values.yaml')
ENGINE = 'quay.io/metal3-io/ironic@sha256:388c1420dcde9b7bbcb1a7ec8ce8803720becf125cc8db4b160ba9bfca67fbb6'
DATABASE = 'docker.io/library/mariadb@sha256:2b25eed044d8a905fc485627cd479a424b44561ae5f5a39b63cc3e89edbb20d8'


def command(*args, check=True):
    return subprocess.run(args, check=check, cwd=ROOT, capture_output=True, text=True)


def helm(*values):
    result = command('helm', 'template', 'example', CHART, *values)
    return {(item['kind'], item['metadata']['name']): item for item in yaml.safe_load_all(result.stdout) if item}


def compose(*profile):
    return json.loads(command('docker', 'compose', '-f', COMPOSE, *profile, 'config', '--format', 'json').stdout)


class IronicPackagingTest(unittest.TestCase):
    def test_opt_in_and_standalone(self):
        self.assertEqual({}, helm())
        self.assertEqual({}, compose().get('services', {}))
        defaults = yaml.safe_load((ROOT / 'deploy/compose/compose.yaml').read_text())
        self.assertNotIn('ironic', str(defaults))
        app_chart = yaml.safe_load((ROOT / 'deploy/charts/proxcloud/Chart.yaml').read_text())
        self.assertNotIn('proxcloud-ironic', str(app_chart.get('dependencies', [])))

    def test_compose_isolation_and_start_order(self):
        source = yaml.safe_load((ROOT / COMPOSE).read_text())['services']
        rendered = compose('--profile', 'ironic')
        services, networks = rendered['services'], rendered['networks']
        self.assertEqual({'mariadb', 'schema', 'conductor', 'portal-api', 'media'}, set(services))
        self.assertEqual({'database'}, set(services['mariadb']['networks']))
        self.assertEqual({'database'}, set(services['schema']['networks']))
        self.assertEqual({'bmc', 'install'}, set(services['media']['networks']))
        self.assertEqual({'database', 'portal', 'rpc'}, set(services['portal-api']['networks']))
        self.assertEqual({'bmc', 'database', 'install', 'rpc'}, set(services['conductor']['networks']))
        self.assertTrue(networks['database']['internal'])
        self.assertTrue(networks['rpc']['internal'])
        self.assertEqual(3, len({networks[side]['name'] for side in ('portal', 'install', 'bmc')}))
        for side in ('portal', 'install', 'bmc'):
            self.assertTrue(networks[side]['external'])
        self.assertEqual('service_healthy', services['schema']['depends_on']['mariadb']['condition'])
        for role in ('conductor', 'portal-api'):
            self.assertEqual('service_completed_successfully', services[role]['depends_on']['schema']['condition'])
        for role, service in services.items():
            self.assertEqual(DATABASE if role == 'mariadb' else ENGINE, service['image'])
            self.assertFalse(service.get('ports'))
            self.assertNotIn('network_mode', service)
            for mount in service['volumes']:
                if mount['target'].startswith('/run/ironic'):
                    self.assertTrue(mount['read_only'])
                    self.assertEqual(mount['type'], 'bind')
                    # Compose versions can omit false from rendered JSON. The source must explicitly opt out.
                    original, = (v for v in source[role]['volumes'] if v['target'] == mount['target'])
                    self.assertIs(original['bind']['create_host_path'], False)
                    self.assertIs(mount.get('bind', {}).get('create_host_path', False), False)
        self.assertIn('/var/lib/mysql', {v['target'] for v in services['mariadb']['volumes']})

    def test_compose_rpc_pool_excludes_conductor_address(self):
        for subnet, pool, address in (('', '', ''), ('192.0.2.0/24', '192.0.2.64/26', '192.0.2.10')):
            with self.subTest(subnet=subnet or 'default'), patch.dict(os.environ, {
                'IRONIC_COMPOSE_RPC_SUBNET': subnet,
                'IRONIC_COMPOSE_RPC_IP_RANGE': pool,
                'IRONIC_COMPOSE_RPC_IP': address,
            }):
                rendered = compose('--profile', 'ironic')
                rpc, = rendered['networks']['rpc']['ipam']['config']
                conductor = ip_address(rendered['services']['conductor']['networks']['rpc']['ipv4_address'])
                dynamic = ip_network(rpc['ip_range'])
                self.assertTrue(dynamic.subnet_of(ip_network(rpc['subnet'])))
                self.assertIn(conductor, ip_network(rpc['subnet']))
                self.assertNotIn(conductor, dynamic)

    def test_compose_rpc_upgrade_documents_profiled_restart(self):
        guide = (ROOT / 'docs/ironic-packaging.md').read_text(encoding='utf-8')
        lifecycle = guide.split('## Qualification and lifecycle\n', 1)[1]
        prefix = f'docker compose --profile ironic -f {COMPOSE}'
        self.assertEqual([f'{prefix} down', f'{prefix} up -d'],
                         [line for line in lifecycle.splitlines() if line.startswith('docker compose ')])

    def test_helm_isolation_and_start_order(self):
        rendered = helm('-f', FIXTURE)
        self.assertEqual(10, len(rendered))
        self.assertTrue(all(kind not in {'Secret', 'PersistentVolumeClaim', 'Ingress'} for kind, _ in rendered))
        engine = rendered['Deployment', 'example-ironic']['spec']
        self.assertEqual(1, engine['replicas'])
        self.assertEqual('Recreate', engine['strategy']['type'])
        pod = engine['template']['spec']
        self.assertFalse(pod.get('hostNetwork'))
        self.assertFalse(pod['automountServiceAccountToken'])
        self.assertEqual(['schema'], [c['name'] for c in pod['initContainers']])
        for c in pod['initContainers'] + pod['containers']:
            self.assertEqual(ENGINE, c['image'])
            self.assertTrue(c['securityContext']['readOnlyRootFilesystem'])
            self.assertFalse(any('hostPort' in p for p in c.get('ports', [])))
            self.assertFalse(any('PASSWORD' in e['name'] for e in c.get('env', [])))
        database = rendered['StatefulSet', 'example-ironic-db']['spec']
        self.assertEqual(1, database['replicas'])
        self.assertEqual(DATABASE, database['template']['spec']['containers'][0]['image'])
        for (kind, _), item in rendered.items():
            if kind == 'Service':
                self.assertEqual('ClusterIP', item['spec'].get('type', 'ClusterIP'))
                self.assertNotIn('externalIPs', item['spec'])
        policy = rendered['NetworkPolicy', 'example-ironic-engine']['spec']
        ingress = {rule['from'][0]['ipBlock']['cidr']: {p['port'] for p in rule['ports']}
                   for rule in policy['ingress'] if 'ipBlock' in rule['from'][0]}
        self.assertEqual({'192.0.2.10/32': {6386}, '198.51.100.0/24': {6385, 8443},
                          '203.0.113.0/24': {8444}}, ingress)
        self.assertNotIn(6189, {p['port'] for rule in policy['ingress'] for p in rule['ports']})
        db_policy = rendered['NetworkPolicy', 'example-ironic-db']['spec']
        self.assertEqual([], db_policy['egress'])
        with_iso = helm('-f', FIXTURE, '--set-string', 'isoServer.cidr=192.0.2.20/32', '--set', 'isoServer.port=3000')
        added = [rule for rule in with_iso['NetworkPolicy', 'example-ironic-engine']['spec']['egress'] if rule not in policy['egress']]
        self.assertEqual([{'to': [{'ipBlock': {'cidr': '192.0.2.20/32'}}], 'ports': [{'protocol': 'TCP', 'port': 3000}]}], added)
        # The address of a new Proxmox server, here inside the BMC network: four ports more and nothing else.
        with_hosts = helm('-f', FIXTURE, '--set-string', 'networks.hosts=203.0.113.20/32')
        opened = with_hosts.pop(('NetworkPolicy', 'example-ironic-engine'))['spec']
        for side, peer, ports in (('ingress', 'from', (6385, 8443)), ('egress', 'to', (9999, 8443))):
            self.assertEqual([{peer: [{'ipBlock': {'cidr': '203.0.113.20/32'}}], 'ports': [{'protocol': 'TCP', 'port': p} for p in ports]}],
                             [rule for rule in opened[side] if rule not in policy[side]])
            self.assertEqual(policy[side], [rule for rule in opened[side] if rule in policy[side]])
        self.assertEqual({k: v for k, v in rendered.items() if k != ('NetworkPolicy', 'example-ironic-engine')}, with_hosts)
        self.assertEqual('engine', db_policy['ingress'][0]['from'][0]['podSelector']['matchLabels']['app.kubernetes.io/component'])

    def test_helm_requires_safe_inputs(self):
        cases = (
            ('existingSecrets.rpc=', 'name an existing resource'),
            ('existingClaims.artifacts=fake-ironic-media', 'separate existing PVCs'),
            ('endpoints.agent=http://x.example.invalid', 'HTTPS origin'),
            ('networks.install=0.0.0.0/0', 'non-/0 IPv4 CIDR'),
            ('isoServer.cidr=0.0.0.0/0', 'non-/0 IPv4 CIDR'),
            ('networks.hosts=0.0.0.0/0', 'networks.hosts must be an explicit non-/0 IPv4 CIDR'),
            ('networks.hosts=198.51.100.7', 'non-/0 IPv4 CIDR'),
            ('networks.bmc=198.51.100.8/32', 'non-overlapping'),
            ('ipa.kernelSHA256=not-a-hash', 'verified SHA-256'),
        )
        for value, message in cases:
            with self.subTest(value=value):
                result = command('helm', 'template', 'example', CHART, '-f', FIXTURE,
                                 '--set-string', value, check=False)
                self.assertNotEqual(0, result.returncode)
                self.assertIn(message, result.stderr)

    def test_shared_native_config_defaults(self):
        files = ROOT / CHART / 'files'
        ast.parse((files / 'start.py').read_text())
        conductor = configparser.ConfigParser(interpolation=None)
        portal = configparser.ConfigParser(interpolation=None)
        conductor.read([files / 'common.conf', files / 'conductor.conf'])
        portal.read([files / 'common.conf', files / 'portal.conf'])
        self.assertTrue(conductor.getboolean('api', 'enable_ramdisk_endpoints'))
        self.assertFalse(portal.getboolean('api', 'enable_ramdisk_endpoints'))
        self.assertTrue(conductor.getboolean('conductor', 'node_history'))
        self.assertTrue(conductor.getboolean('conductor', 'record_step_flows_in_history'))
        self.assertFalse(conductor.getboolean('conductor', 'automated_clean'))
        self.assertFalse(conductor.getboolean('conductor', 'force_power_state_during_sync'))
        self.assertIn('redfish', conductor['DEFAULT']['enabled_firmware_interfaces'].split(','))
        self.assertFalse(conductor.getboolean('deploy', 'fast_track'))
        self.assertGreater(conductor.getint('deploy', 'erase_devices_priority'), 0)
        self.assertEqual(0, conductor.getint('deploy', 'erase_devices_metadata_priority'))
        self.assertEqual('none', conductor['dhcp']['dhcp_provider'])
        self.assertEqual('http_basic', portal['DEFAULT']['auth_strategy'])
        for conf in (conductor, portal):
            self.assertTrue(conf.getboolean('api', 'enable_ssl_api'))
            self.assertFalse(conf.getboolean('DEFAULT', 'debug'))
        self.assertTrue(conductor.getboolean('json_rpc', 'use_ssl'))
        self.assertTrue(portal.getboolean('json_rpc', 'client_use_ssl'))
        self.assertTrue(conductor['pxe']['images_path'].startswith('/shared/state/'))
        self.assertTrue(conductor['pxe']['instance_master_path'].startswith('/shared/state/'))
        self.assertIn('ipa-inspection-collectors=default,logs,pci-devices', conductor['redfish']['kernel_append_params'].split())
        media = (files / 'media.conf').read_text()
        self.assertIn('Options None', media)
        self.assertNotIn('Options Indexes', media)
        self.assertIn('<Directory /shared/html/agent_images>', media)
        self.assertIn('<Directory /shared/html/redfish>', media)


if __name__ == '__main__':
    unittest.main()
