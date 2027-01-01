"""Stage 30 HA edge; local unit fixtures only, no kubectl or cluster."""
import contextlib
import copy
import io
import json
import os
import subprocess
import sys
import tempfile
import types
import unittest
from pathlib import Path
from unittest.mock import patch

import yaml

INSTALLER = Path(__file__).resolve().parents[1]
PLAY = INSTALLER / 'playbooks'
TASK = PLAY / 'tasks/mgmt-ha-edge.yml'
VALUES_TEXT = (PLAY / 'templates/mgmt-ha-edge-traefik.yml.j2').read_text()
VALUES = yaml.safe_load(VALUES_TEXT)
EDGE = types.ModuleType('edge')
exec(compile((PLAY / 'templates/mgmt-ha-edge.py.j2').read_text(), 'mgmt-ha-edge', 'exec'), EDGE.__dict__)


def deployment(name):
    return {'metadata': {'resourceVersion': 'r1', 'generation': 8},
            'spec': {'replicas': 3, 'strategy': EDGE.ROLLING, 'selector': {'matchLabels': EDGE.LABEL[name]},
                     'template': {'spec': {'nodeSelector': EDGE.ETCD, 'affinity': {'podAntiAffinity': {
                         'requiredDuringSchedulingIgnoredDuringExecution': [EDGE.required_term(name)]}},
                         'containers': [{'name': name, 'args': VALUES['additionalArguments']}]}}},
            'status': {'replicas': 3, 'readyReplicas': 3, 'updatedReplicas': 3, 'availableReplicas': 3, 'observedGeneration': 8}}


class Edge(unittest.TestCase):
    def setUp(self):
        self.nodes = ['server-1', 'server-2', 'server-3']
        self.inventory = {'host-' + n: n for n in self.nodes}
        self.deploys = {n: deployment(n) for n in EDGE.LABEL}
        self.planned = {'inventory': self.inventory, 'config_exists': False, 'values': VALUES_TEXT}
        self.middleware = self.config = None
        self.pods = [{'metadata': {}, 'spec': {'nodeName': n}, 'status': {'conditions': [{'type': 'Ready', 'status': 'True'}]}}
                     for n in self.nodes]
        self.writes = []
        self.addCleanup(patch.stopall)
        patch.object(EDGE, 'get', self.get).start()
        patch.object(EDGE, 'kubectl', self.write).start()

    def get(self, kind, *args):
        if kind == 'nodes':
            return {'items': [{'metadata': {'name': n, 'labels': {'kubernetes.io/hostname': n}},
                               'status': {'addresses': [], 'conditions': [{'type': 'Ready', 'status': 'True'}]}} for n in self.nodes]}
        if kind == 'deployment':
            return self.deploys[args[0]]
        if kind == 'pods':
            return {'items': self.pods}
        if kind == 'helmchartconfigs.helm.cattle.io':
            return self.config
        self.assertEqual(kind, 'middlewares.traefik.io')
        return self.middleware

    def write(self, *args, body):
        self.writes.append((args, body))

    def test_values_match_lab_safety_settings(self):
        self.assertEqual(VALUES['deployment'], {'replicas': 3, 'kind': 'Deployment'})
        self.assertEqual(VALUES['updateStrategy'], EDGE.ROLLING)
        self.assertEqual(VALUES['nodeSelector'], EDGE.ETCD)
        self.assertEqual(VALUES['affinity']['podAntiAffinity']['requiredDuringSchedulingIgnoredDuringExecution'],
                         [EDGE.required_term('traefik')])
        self.assertIn('--serverstransport.forwardingtimeouts.dialtimeout=1s', VALUES['additionalArguments'])
        for port in ('web', 'websecure'):
            self.assertIn(f'--entrypoints.{port}.http.middlewares=kube-system-{EDGE.MIDDLEWARE}@kubernetescrd',
                          VALUES['additionalArguments'])
        self.assertEqual(EDGE.RETRY, {'retry': {'attempts': 3}})

    def test_existing_config_and_middleware_are_not_adopted_or_replaced(self):
        site = copy.deepcopy(VALUES)
        site['logs'] = {'general': {'level': 'DEBUG'}}
        site['additionalArguments'].append('--api.debug=true')
        EDGE.main('compatible', {'site': site, 'required': VALUES})
        site['additionalArguments'].append('--serversTransport.forwardingTimeouts.dialTimeout=90s')
        with self.assertRaises(ValueError):
            EDGE.main('compatible', {'site': site, 'required': VALUES})
        self.planned['config_exists'] = True
        self.middleware = {'spec': EDGE.RETRY}
        EDGE.reconcile(self.planned)
        self.assertFalse(self.writes)
        self.middleware = {'spec': {'retry': {'attempts': 6}}}
        with self.assertRaisesRegex(ValueError, 'middleware is incompatible'):
            EDGE.reconcile(self.planned)
        self.assertFalse(self.writes)

    def test_uploads_take_an_hour_with_and_without_ha(self):
        self.assertLessEqual(set(EDGE.UPLOADS), set(VALUES['additionalArguments']))
        EDGE.uploads()
        (_, body), = self.writes
        self.assertEqual((body['kind'], body['metadata']), ('HelmChartConfig', {'name': 'traefik', 'namespace': 'kube-system'}))
        alone = yaml.safe_load(body['spec']['valuesContent'])
        self.assertEqual(alone, {'additionalArguments': [
            f'--entrypoints.{port}.transport.respondingtimeouts.readtimeout=3660s' for port in ('web', 'websecure')]})
        # Neither our own configuration nor one of the site is written again.
        for text, said in ((body['spec']['valuesContent'], ''), (VALUES_TEXT, ''), ('logs: {}', 'missing\n'),
                           ('ports: {websecure: {transport: {respondingTimeouts: {readTimeout: 0}}}}', '')):
            self.config = {'spec': {'valuesContent': text}}
            with contextlib.redirect_stdout(io.StringIO()) as out:
                EDGE.uploads()
            self.assertEqual((out.getvalue(), len(self.writes)), (said, 1), text)

    def test_ha_upgrades_only_the_installers_own_values(self):
        def compatible(site):
            with contextlib.redirect_stdout(io.StringIO()) as out:
                EDGE.main('compatible', {'site': site, 'required': VALUES})
            return out.getvalue()
        self.assertEqual(compatible(copy.deepcopy(EDGE.ALONE)), 'replace\n')
        with self.assertRaises(ValueError):
            compatible({**EDGE.ALONE, 'logs': {}})
        # The original HA values had no upload timeouts. Any site addition stays untouched.
        site = EDGE.ha_values(VALUES)
        self.assertNotIn('readtimeout', str(site))
        self.assertEqual(compatible(site), 'replace\n')
        self.assertEqual(compatible(VALUES), '')
        self.assertEqual(compatible({**site, 'logs': {}}), '')
        site['additionalArguments'].append('--entrypoints.websecure.transport.respondingtimeouts.readtimeout=2h')
        self.assertEqual(compatible(site), '')
        self.deploys['traefik']['spec']['template']['spec']['containers'][0]['args'] = site['additionalArguments']
        EDGE.ready(VALUES)

        self.middleware = {'spec': EDGE.RETRY}
        EDGE.reconcile({**self.planned, 'config_exists': True, 'replace': 'r7'})
        (args, body), = self.writes
        self.assertEqual(args[:3], ('patch', 'helmchartconfigs.helm.cattle.io', 'traefik'))
        self.assertEqual(body, {'metadata': {'resourceVersion': 'r7'}, 'spec': {'valuesContent': VALUES_TEXT}})

    def test_stage_30_sets_the_upload_timeouts_through_kubectl(self):
        tasks = yaml.safe_load((PLAY / '30-mgmt-cluster.yml').read_text())[1]['tasks'][1:]
        for config, created, warned in (('', True, False), (json.dumps({'spec': {'valuesContent': 'logs: {}'}}), False, True)):
            with tempfile.TemporaryDirectory(dir=INSTALLER) as temp:
                directory = Path(temp)
                (directory / 'templates').symlink_to(PLAY / 'templates', target_is_directory=True)
                (directory / 'config').write_text(config)
                (directory / 'k3s').write_text(f'#!/bin/sh\ncase "$*" in *" get "*) cat {temp}/config ;; *" create "*) cat > {temp}/created ;; esac\n')
                (directory / 'k3s').chmod(0o755)
                (directory / 'test.yml').write_text(yaml.safe_dump([{'hosts': 'localhost', 'gather_facts': False, 'tasks': tasks}], sort_keys=False))
                env = dict(os.environ, ANSIBLE_CONFIG=str(INSTALLER / 'ansible.cfg'), ANSIBLE_LOCAL_TEMP=str(directory / 'local'),
                           PATH=temp + ':' + os.environ['PATH'])
                proc = subprocess.run([str(Path(sys.executable).with_name('ansible-playbook')), '-i', 'localhost,', '-c', 'local', 'test.yml'],
                                      capture_output=True, text=True, cwd=directory, env=env)
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                self.assertEqual((directory / 'created').exists(), created)
                self.assertEqual('sets no read timeout' in proc.stdout, warned, proc.stdout)
                if created:
                    self.assertEqual(yaml.safe_load(json.loads((directory / 'created').read_text())['spec']['valuesContent']), EDGE.ALONE)

    def test_conflict_before_writes_and_single_dispatch(self):
        self.deploys['coredns']['spec']['replicas'] = 5
        with self.assertRaisesRegex(ValueError, 'custom replicas'):
            EDGE.reconcile(self.planned)
        self.assertFalse(self.writes)
        self.deploys['coredns']['spec']['replicas'] = 1
        with patch.object(EDGE, 'kubectl', side_effect=ValueError('unknown outcome')) as write:
            with self.assertRaisesRegex(ValueError, 'unknown outcome'):
                EDGE.reconcile(self.planned)
            self.assertEqual(write.call_count, 1)
        EDGE.reconcile(self.planned)
        self.assertEqual([a[0] for a, _ in self.writes], ['create', 'create', 'patch'])
        self.assertEqual(self.writes[1][1]['spec']['valuesContent'], VALUES_TEXT)
        self.assertEqual(self.writes[2][1]['metadata'], {'resourceVersion': 'r1'})

    def test_dns_preserves_other_affinity_selectors_labels_and_arrays(self):
        dep = self.deploys['coredns']
        pod = dep['spec']['template']['spec']
        pod['nodeSelector'] = {'kubernetes.io/os': 'linux'}
        site_rule = {'topologyKey': 'zone', 'labelSelector': {'matchLabels': {'site': 'rack1'}}}
        pod['affinity'] = {'nodeAffinity': {'example': 1}, 'podAntiAffinity': {
            'preferredDuringSchedulingIgnoredDuringExecution': [], 'requiredDuringSchedulingIgnoredDuringExecution': [site_rule]}}
        change = EDGE.dns_patch(dep)['spec']['template']['spec']
        self.assertEqual(change, {'nodeSelector': EDGE.ETCD, 'affinity': {'podAntiAffinity': {
            'requiredDuringSchedulingIgnoredDuringExecution': [site_rule, EDGE.required_term('coredns')]}}})

    def test_node_count_and_inventory_before_any_writes(self):
        self.inventory['host-server-1'] = 'server-2'
        with self.assertRaisesRegex(ValueError, 'distinct etcd'):
            EDGE.reconcile(self.planned)
        self.nodes.pop()
        with self.assertRaisesRegex(ValueError, 'three etcd'):
            EDGE.reconcile(self.planned)
        self.assertFalse(self.writes)

    def test_ready_requires_observed_ha_spec_and_three_distinct_live_ready_pods(self):
        EDGE.ready(VALUES)
        for field in ('replicas', 'availableReplicas', 'updatedReplicas', 'readyReplicas', 'observedGeneration'):
            with patch.dict(self.deploys['traefik']['status'], {field: 1}), self.assertRaisesRegex(ValueError, 'rollout'):
                EDGE.ready(VALUES)
        with patch.dict(self.pods[0]['spec'], nodeName='server-2'), self.assertRaisesRegex(ValueError, 'Ready pod'):
            EDGE.ready(VALUES)
        with patch.dict(self.pods[0]['metadata'], deletionTimestamp='now'), self.assertRaisesRegex(ValueError, 'Ready pod'):
            EDGE.ready(VALUES)
        with patch.dict(self.pods[0]['status'], conditions=[]), self.assertRaisesRegex(ValueError, 'Ready pod'):
            EDGE.ready(VALUES)
        self.assertFalse(self.writes)

    def test_ansible_gates_and_renders_existing_values_without_k3s(self):
        # Render the actual tasks/lookup paths using only ansible assert/set_fact. Never execute a remote command.
        block = yaml.safe_load(TASK.read_text())[0]
        tasks = block['block']
        self.assertFalse(any('retries' in task or 'until' in task for task in tasks[:-1]))
        self.assertEqual(tasks[-1]['ansible.builtin.command']['argv'][-1], 'ready')
        with tempfile.TemporaryDirectory(dir=INSTALLER) as temp:
            directory = Path(temp)
            (directory / 'templates').symlink_to(PLAY / 'templates', target_is_directory=True)
            block['block'] = [tasks[0], tasks[1], {'ansible.builtin.assert': {'that': [
                'pc_edge_values is string', 'pc_edge_site_values == pc_edge_values | from_yaml',
                "'def ready(values):' in pc_edge_program", "pc_edge_inventory == {'one':'1.1.1.1','two':'two','three':'three'}",
                "pc_plan.replace == 'r7' and pc_plan.config_exists"]}, 'vars': {
                    'pc_plan': tasks[-2]['ansible.builtin.command']['stdin'].replace('| to_json', '')}},
                tasks[-3], {'ansible.builtin.debug': {'msg': 'EDGE_ENABLED'}}]
            play = {'hosts': 'localhost', 'gather_facts': False, 'vars': {
                'pc_edge_config': {'stdout': json.dumps({'metadata': {'resourceVersion': 'r7'}, 'spec': {'valuesContent': VALUES_TEXT}})},
                'pc_edge_compatible': {'rc': 0, 'stdout_lines': ['replace']}}, 'tasks': [block]}
            inventory = {'mgmt': {'hosts': {'one': {'ansible_host': '1.1.1.1'}, 'two': {}, 'three': {}}}}
            (directory / 'inventory.yml').write_text(yaml.safe_dump(inventory))
            (directory / 'test.yml').write_text(yaml.safe_dump([play], sort_keys=False))
            env = dict(os.environ, ANSIBLE_CONFIG=str(INSTALLER / 'ansible.cfg'), ANSIBLE_LOCAL_TEMP=str(directory / 'local'))
            for mode, check, enabled in [(False, False, False), ('off', False, False), ('database', False, True),
                                         ('on', False, True), (True, False, True), ('database', True, False)]:
                proc = subprocess.run([str(Path(sys.executable).with_name('ansible-playbook')), '-i', 'inventory.yml',
                                       '-e', json.dumps({'pc': {'mgmt': {'ha': mode}}}), *(['--check'] if check else []),
                                       'test.yml'], capture_output=True, text=True, cwd=directory, env=env)
                self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
                self.assertEqual('msg: EDGE_ENABLED' in proc.stdout, enabled, proc.stdout)


if __name__ == '__main__':
    unittest.main()
