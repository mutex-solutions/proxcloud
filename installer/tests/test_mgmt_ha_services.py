#!/usr/bin/env python3
"""Offline VIP service rendering and chart contracts."""
import os
import json
import subprocess
import sys
import unittest
from pathlib import Path

import jinja2
import yaml

INSTALLER = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(INSTALLER / 'filter_plugins'))
from ha_inventory import ha_inventory_problem
CHART = INSTALLER.parent / 'deploy/charts/proxcloud'
NAME = 'mgmt-ha-services.yml.j2'
ANNOTATION = 'kube-vip.io/loadbalancerIPs'


def inputs():
    return {'ha': 'on', 'placement': 'pve-vm', 'vip': '192.0.2.5', 'gateway_vip': '192.0.2.6',
            'vm': {'servers': 3, 'nodes': ['pve-a', 'pve-b', 'pve-c'],
                   'ips': ['192.0.2.2/29', '192.0.2.3/29', '192.0.2.4/29'], 'gateway': '192.0.2.1'}}


def source(name, namespace, selector, ports):
    return {'apiVersion': 'v1', 'kind': 'Service', 'metadata': {'name': name, 'namespace': namespace},
            'spec': {'selector': selector, 'ports': ports, 'type': 'LoadBalancer',
                     'loadBalancerSourceRanges': ['198.51.100.0/25']}}


def sources():
    # Deliberately synthetic selectors and target ports, not the actual bundled K3s chart.
    ingress = source('ingress-fixture', 'ingress-test', {'example.test/component': 'ingress'},
                     [{'port': 443, 'name': 'tls', 'targetPort': 1443}, {'port': 80, 'targetPort': 'http-test'}])
    gateway = source('proxcloud-csi-gateway', 'portal-test', {'example.test/component': 'gateway'},
                     [{'port': 8443, 'name': 'csi-gateway', 'targetPort': 'csi-gateway'}])
    return ingress, gateway


def reject(message):
    raise jinja2.TemplateRuntimeError(message)


def render(mgmt, mode='split', ingress=None, gateway=None, validator=None, on_reject=reject, stream=False):
    env = jinja2.Environment(loader=jinja2.FileSystemLoader(INSTALLER / 'playbooks/templates'),
                             undefined=jinja2.StrictUndefined)
    context = dict(mgmt=mgmt, install_mode=mode, ingress_source=ingress, gateway_source=gateway,
                   portal_namespace='portal-test', reject=on_reject)
    if validator is not None:
        context['ha_inventory_problem'] = validator
    template = env.get_template(NAME)
    if stream:
        return template.generate(context)
    return [doc for doc in yaml.safe_load_all(template.render(context)) if doc is not None]


def split_render(validator):
    ingress, gateway = sources()
    return render(inputs(), ingress=ingress, gateway=gateway, validator=validator)


class OfflineRendering(unittest.TestCase):
    def test_off_omitted_and_database_render_nothing_without_sources_or_validator(self):
        for mgmt in ({}, {'ha': 'off'}, {'ha': False}, {'ha': 'database'}):
            with self.subTest(mgmt=mgmt):
                self.assertEqual(render(mgmt), [])

    def test_mode_is_explicit_and_on_requires_inventory_validation(self):
        with self.assertRaisesRegex(jinja2.TemplateRuntimeError, 'unsupported mgmt.ha'):
            render({'ha': 'unknown'})
        with self.assertRaisesRegex(jinja2.TemplateRuntimeError, 'inventory validator'):
            split_render(None)
        with self.assertRaisesRegex(jinja2.TemplateRuntimeError, 'synthetic validator rejected'):
            split_render(lambda _: 'synthetic validator rejected')

    def test_split_renders_two_additive_local_service_objects(self):
        ingress, gateway = sources()
        seen = []
        config = inputs()
        docs = render(config, ingress=ingress, gateway=gateway, validator=lambda value: seen.append(value) or '')
        self.assertEqual(seen, [config])
        self.assertEqual(len(docs), 2)
        for doc, old, vip, ports in zip(docs, (ingress, gateway), ('192.0.2.5', '192.0.2.6'),
                                        ([(80, 'http-test'), (443, 1443)], [(8443, 'csi-gateway')])):
            self.assertEqual((doc['apiVersion'], doc['kind']), ('v1', 'Service'))
            self.assertNotEqual(doc['metadata']['name'], old['metadata']['name'])
            self.assertEqual(doc['metadata']['namespace'], old['metadata']['namespace'])
            self.assertEqual(doc['metadata']['annotations'], {ANNOTATION: vip})
            spec = doc['spec']
            self.assertEqual(spec['externalIPs'], [vip])
            self.assertEqual(spec['type'], 'LoadBalancer')
            self.assertEqual(spec['loadBalancerClass'], 'kube-vip.io/kube-vip-class')
            self.assertEqual(spec['externalTrafficPolicy'], 'Local')
            self.assertEqual(spec['selector'], old['spec']['selector'])
            self.assertEqual(spec['loadBalancerSourceRanges'], old['spec']['loadBalancerSourceRanges'])
            self.assertEqual([(p['port'], p['targetPort']) for p in spec['ports']], ports)
            self.assertTrue(all(p['protocol'] == 'TCP' and 'nodePort' not in p for p in spec['ports']))

    def test_allinone_renders_only_ingress_without_gateway_source(self):
        ingress, _ = sources()
        docs = render(inputs(), 'allinone', ingress=ingress, validator=lambda _: '')
        self.assertEqual(len(docs), 1)
        self.assertEqual(docs[0]['metadata']['annotations'], {ANNOTATION: '192.0.2.5'})

    def test_sources_are_not_guessed_or_substituted(self):
        ingress, gateway = sources()
        with self.assertRaisesRegex(jinja2.TemplateRuntimeError, 'ingress source'):
            render(inputs(), gateway=gateway, validator=lambda _: '')
        with self.assertRaisesRegex(jinja2.TemplateRuntimeError, 'gateway source'):
            render(inputs(), ingress=ingress, validator=lambda _: '')
        ingress['spec']['ports'][1]['protocol'] = 'UDP'
        with self.assertRaisesRegex(jinja2.TemplateRuntimeError, 'TCP 80/443'):
            render(inputs(), ingress=ingress, gateway=gateway, validator=lambda _: '')
        ingress, gateway = sources()
        gateway['spec']['ports'][0]['targetPort'] = 'wrong'
        with self.assertRaisesRegex(jinja2.TemplateRuntimeError, 'csi-gateway'):
            render(inputs(), ingress=ingress, gateway=gateway, validator=lambda _: '')

    def test_empty_selector_and_reused_service_identity_reject(self):
        ingress, gateway = sources()
        ingress['spec']['selector'] = {}
        with self.assertRaisesRegex(jinja2.TemplateRuntimeError, 'selector'):
            render(inputs(), ingress=ingress, gateway=gateway, validator=lambda _: '')
        ingress, gateway = sources()
        ingress['metadata']['name'] = 'proxcloud-ha-ingress'
        with self.assertRaisesRegex(jinja2.TemplateRuntimeError, 'existing Service'):
            render(inputs(), ingress=ingress, gateway=gateway, validator=lambda _: '')

    def test_ingress_target_port_shape_in_both_modes(self):
        for mode in ('allinone', 'split'):
            for invalid in (0, -1, 65536, True, False, 1.5, '443', 'UPPER', 'with_underscore',
                            '-http', 'http-', 'http--tls', 'a' * 16, 'hţtp'):
                with self.subTest(mode=mode, invalid=invalid):
                    ingress, gateway = sources()
                    ingress['spec']['ports'][1]['targetPort'] = invalid
                    with self.assertRaisesRegex(jinja2.TemplateRuntimeError, 'TCP 80/443'):
                        render(inputs(), mode, ingress, gateway, validator=lambda _: '')
            for valid in (1, 65535, 'http', '1-http', 'http-2', 'a' * 15):
                with self.subTest(mode=mode, valid=valid):
                    ingress, gateway = sources()
                    ingress['spec']['ports'][1]['targetPort'] = valid
                    docs = render(inputs(), mode, ingress, gateway, validator=lambda _: '')
                    self.assertEqual(docs[0]['spec']['ports'][0]['targetPort'], valid)

    def test_source_ranges_must_be_lists_and_are_preserved_verbatim(self):
        for role, index in (('ingress', 0), ('gateway', 1)):
            for ranges in (None, '198.51.100.0/25', {'cidr': '198.51.100.0/25'}, ('198.51.100.0/25',), True):
                with self.subTest(role=role, ranges=ranges):
                    original = sources()
                    original[index]['spec']['loadBalancerSourceRanges'] = ranges
                    with self.assertRaisesRegex(jinja2.TemplateRuntimeError, role + ' source.*loadBalancerSourceRanges'):
                        render(inputs(), ingress=original[0], gateway=original[1], validator=lambda _: '')
            for ranges in ([], ['203.0.113.0/24', '198.51.100.0/25', '203.0.113.0/24']):
                with self.subTest(role=role, ranges=ranges):
                    original = sources()
                    original[index]['spec']['loadBalancerSourceRanges'] = ranges
                    docs = render(inputs(), ingress=original[0], gateway=original[1], validator=lambda _: '')
                    self.assertEqual(docs[index]['spec']['loadBalancerSourceRanges'], ranges)
            original = sources()
            del original[index]['spec']['loadBalancerSourceRanges']
            docs = render(inputs(), ingress=original[0], gateway=original[1], validator=lambda _: '')
            self.assertNotIn('loadBalancerSourceRanges', docs[index]['spec'])

    def test_nonraising_rejection_produces_no_documents_even_for_late_error(self):
        for case in ('mode', 'validator absent', 'validator rejected', 'install mode', 'ingress', 'gateway'):
            with self.subTest(case=case):
                mgmt = inputs()
                mode = 'split'
                ingress, gateway = sources()
                validator = lambda _: ''
                if case == 'mode':
                    mgmt['ha'] = 'unknown'
                elif case == 'validator absent':
                    validator = None
                elif case == 'validator rejected':
                    validator = lambda _: 'not valid'
                elif case == 'install mode':
                    mode = 'invalid'
                elif case == 'ingress':
                    ingress['spec']['ports'][1]['targetPort'] = 65536
                else:
                    gateway['spec']['ports'][0]['targetPort'] = 'wrong'
                rejections = []

                def returns_yaml(message):
                    rejections.append(message)
                    return '---\nkind: Service\n'

                self.assertEqual(render(mgmt, mode, ingress, gateway, validator, on_reject=returns_yaml), [])
                self.assertEqual(len(rejections), 1)

    def test_split_stream_never_emits_ingress_if_gateway_namespace_rejects(self):
        ingress, gateway = sources()
        gateway['metadata']['namespace'] = 'not-portal'
        stream = render(inputs(), ingress=ingress, gateway=gateway, validator=lambda _: '',
                        on_reject=lambda _: '', stream=True)
        self.assertEqual(''.join(stream).strip(), '')


class VerifiedValidator(unittest.TestCase):
    def test_ansible_derives_the_two_services_from_live_shapes(self):
        from ansible.parsing.dataloader import DataLoader
        from ansible.plugins.loader import init_plugin_loader
        from ansible.template import Templar

        init_plugin_loader([])
        loader = DataLoader()
        books = INSTALLER / 'playbooks'
        loader.set_basedir(str(books))
        tasks = yaml.safe_load((books / 'tasks/mgmt-ha-vips.yml').read_text())
        task = next(t for t in tasks if 'ansible.builtin.set_fact' in t)
        ingress, gateway = sources()
        ingress['metadata'].update(name='traefik', namespace='kube-system')
        for mode, expected in [('allinone', ['proxcloud-ha-ingress']),
                               ('split', ['proxcloud-ha-ingress', 'proxcloud-ha-csi-gateway'])]:
            with self.subTest(mode=mode):
                env = {**task['vars'], 'pc': {'mgmt': inputs(), 'mode': mode}, 'ns': 'portal-test',
                       'groups': {'mgmt': []}, 'hostvars': {}, 'pc_ha_ingress': {'stdout': json.dumps(ingress)},
                       'pc_ha_gateway': {'stdout': json.dumps(gateway)} if mode == 'split' else {'skipped': True}}
                services = Templar(loader=loader, variables=env).template(task['ansible.builtin.set_fact']['pc_ha_services'])
                self.assertEqual([s['metadata']['name'] for s in services], expected)
                for item in services:
                    self.assertEqual(item['metadata']['labels']['app.kubernetes.io/managed-by'], 'proxcloud-installer')
                    self.assertEqual(item['spec']['externalTrafficPolicy'], 'Local')
                # The gateway admits only the services nodes: the installer host must not probe it.
                probe = next(t for t in tasks if 'ansible.builtin.wait_for' in t)
                probed = Templar(loader=loader, variables={'pc_ha_services': services}).template(probe['loop'])
                self.assertEqual([(s['spec']['externalIPs'][0], p['port']) for s, p in probed],
                                 [('192.0.2.5', 80), ('192.0.2.5', 443)])

    def test_validator_accepts_valid_and_rejects_invalid_declared_inputs(self):
        validator = ha_inventory_problem
        self.assertEqual(len(split_render(validator)), 2)
        ingress, gateway = sources()
        cases = [({'vip': ''}, 'mgmt.vip'), ({'gateway_vip': '192.0.2.5'}, 'overlaps mgmt.vip'),
                 ({'gateway_vip': '192.0.2.3'}, 'management address'),
                 ({'vm': {**inputs()['vm'], 'nodes': ['pve-a', 'pve-b', 'pve-a']}}, 'mgmt.vm.nodes')]
        for override, error in cases:
            with self.subTest(override=override):
                config = {**inputs(), **override}
                with self.assertRaisesRegex(jinja2.TemplateRuntimeError, error):
                    render(config, ingress=ingress, gateway=gateway, validator=validator)


class RealHelmContract(unittest.TestCase):
    def test_gateway_matches_rendered_service_deployment_and_existing_access_policy(self):
        if os.environ.get('HA_T3_HELM_CONTRACT') != '1':
            self.skipTest('set HA_T3_HELM_CONTRACT=1 with offline, checksum-verified chart dependencies')
        subprocess.run(['sha256sum', '-c', '../charts.sha256'], cwd=CHART / 'charts', check=True, capture_output=True)
        command = ['helm', 'template', 'proxcloud', str(CHART), '--namespace', 'portal-test', '--set',
                   'fullnameOverride=proxcloud,api.encryptionKey=validation-only,postgresql.auth.password=validation-only,'
                   'api.csiGateway.enabled=true,api.csiGateway.url=https://gateway.example.test:8443,'
                   'api.csiGateway.allowedCIDRs[0]=198.51.100.0/25']
        docs = [doc for doc in yaml.safe_load_all(subprocess.check_output(command, timeout=120)) if doc]
        select = lambda kind, name: next(d for d in docs if d['kind'] == kind and d['metadata']['name'] == name)
        actual = select('Service', 'proxcloud-csi-gateway')
        policy = select('NetworkPolicy', 'proxcloud-api-csi-gateway')
        deployment = select('Deployment', 'proxcloud-api')
        ingress, _ = sources()
        _, added = render(inputs(), ingress=ingress, gateway=actual, validator=lambda _: '')
        self.assertEqual(added['metadata']['namespace'], 'portal-test')
        selector = added['spec']['selector']
        self.assertEqual(selector, actual['spec']['selector'])
        self.assertEqual(selector, deployment['spec']['selector']['matchLabels'])
        self.assertEqual(selector, policy['spec']['podSelector']['matchLabels'])
        self.assertTrue(selector.items() <= deployment['spec']['template']['metadata']['labels'].items())
        self.assertEqual(added['spec']['ports'], [{**actual['spec']['ports'][0], 'protocol': 'TCP'}])
        self.assertIn({'from': [{'ipBlock': {'cidr': '198.51.100.0/25'}}], 'ports': [{'port': 8443}]},
                      policy['spec']['ingress'])


if __name__ == '__main__':
    unittest.main()
