#!/usr/bin/env python3
"""Offline management inventory and preflight checks."""
import sys
import unittest
from copy import deepcopy
from pathlib import Path

import yaml

INSTALLER = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(INSTALLER / 'filter_plugins'))
from ha_inventory import FilterModule, ha_inventory_problem


def pve_config():
    return {'ha': 'on', 'placement': 'pve-vm', 'vip': '192.0.2.40', 'gateway_vip': '192.0.2.41',
            'vm': {'servers': 3, 'nodes': ['pve-a', 'pve-b', 'pve-c'],
                   'ips': ['192.0.2.31/24', '192.0.2.32/24', '192.0.2.33/24'], 'gateway': '192.0.2.1'}}


def ssh_config():
    return {'ha': 'on', 'placement': 'ssh', 'vip': '198.51.100.40', 'gateway_vip': '198.51.100.41'}, {
        f'mgmt-{i}': {'failure_domain': f'machine-{i}', 'management_cidr': f'198.51.100.{30 + i}/24'}
        for i in range(1, 4)}


class HAInventory(unittest.TestCase):
    def test_valid_declared_vm_and_ssh_inputs(self):
        mgmt, hosts = ssh_config()
        self.assertEqual(ha_inventory_problem(pve_config()), '')
        self.assertEqual(ha_inventory_problem(mgmt, hosts, {'gateway': '198.51.100.1'}), '')

    def test_six_distinct_addresses_fit_in_the_usable_space_of_a_slash_29(self):
        mgmt = pve_config()
        mgmt['vm'].update(ips=[f'192.0.2.{i}/29' for i in (2, 3, 4)], gateway='192.0.2.1')
        mgmt.update(vip='192.0.2.5', gateway_vip='192.0.2.6')
        self.assertEqual(ha_inventory_problem(mgmt, reserved={'route gateway': '192.0.2.1/32'}), '')

    def test_filter_contract_and_purity(self):
        validate = FilterModule().filters()['pc_mgmt_ha_inventory_problem']
        mgmt, hosts = ssh_config()
        reserved = {'gateway': '198.51.100.1', 'pool': '198.51.100.60-198.51.100.70'}
        before = deepcopy((mgmt, hosts, reserved))
        self.assertEqual(validate(mgmt, hosts, reserved), '')
        self.assertEqual((mgmt, hosts, reserved), before)

    def test_off_and_default_ignore_ha_only_inputs(self):
        self.assertEqual(ha_inventory_problem({}), '')
        for mode in ('off', 'OFF', 'false', False):
            with self.subTest(mode=mode):
                self.assertEqual(ha_inventory_problem({'ha': mode, 'placement': 7, 'vip': []}, 5, None), '')

    def test_unsupported_modes_do_not_pass_as_off(self):
        for mode in ('maybe', None, 0, 1, [], ' on '):
            with self.subTest(mode=mode):
                self.assertIn('mgmt.ha', ha_inventory_problem({'ha': mode}))
        self.assertIn('mgmt.ha', ha_inventory_problem({'ha': 10**5000}))

    def test_requires_a_supported_placement(self):
        self.assertIn('mgmt.placement', ha_inventory_problem({'ha': 'on'}))
        self.assertIn('mgmt', ha_inventory_problem(None))

    def test_vm_count_and_three_explicit_distinct_failure_domains(self):
        for count in (None, 1, '3', 3.0, 4):
            with self.subTest(count=count):
                mgmt = pve_config()
                mgmt['vm']['servers'] = count
                self.assertIn('mgmt.vm.servers', ha_inventory_problem(mgmt))
        for nodes in ([], ['a', 'b'], ['a', 'a', 'b'], ['a', 'a ', 'b'], ['a', ' ', 'b'],
                      ['a', {}, 'b'], ['a', 'b', 'c', 'd'], 'abc'):
            with self.subTest(nodes=nodes):
                mgmt = pve_config()
                mgmt['vm']['nodes'] = nodes
                self.assertIn('mgmt.vm.nodes', ha_inventory_problem(mgmt))

    def test_ssh_hosts_require_distinct_nonblank_domain_labels(self):
        for hosts in (None, {}, {'a': {}}, ['a', 'b', 'c']):
            with self.subTest(hosts=hosts):
                mgmt, _ = ssh_config()
                self.assertIn('three inventory management hosts', ha_inventory_problem(mgmt, hosts))
        for label in ('machine-2', ' ', None, ['machine-1']):
            with self.subTest(label=label):
                mgmt, hosts = ssh_config()
                hosts['mgmt-1']['failure_domain'] = label
                self.assertIn('failure_domain', ha_inventory_problem(mgmt, hosts))

    def test_requires_three_distinct_usable_interface_cidrs_on_one_subnet(self):
        for ips in (None, ['192.0.2.31/24'], ['192.0.2.31/24'] * 3,
                    ['192.0.2.31/24', '192.0.2.31/25', '192.0.2.33/24'],
                    ['192.0.2.31', '192.0.2.32/24', '192.0.2.33/24'],
                    ['192.0.2.0/24', '192.0.2.32/24', '192.0.2.33/24'],
                    ['192.0.2.31/24', '192.0.2.255/24', '192.0.2.33/24'],
                    ['192.0.2.31/24', '192.0.2.32/25', '192.0.2.33/24'],
                    ['192.0.2.31/24', '198.51.100.32/24', '192.0.2.33/24'],
                    ['192.0.2.31/24', '2001:db8::32/64', '192.0.2.33/24']):
            with self.subTest(ips=ips):
                mgmt = pve_config()
                mgmt['vm']['ips'] = ips
                self.assertIn('mgmt.vm.ips', ha_inventory_problem(mgmt))
        mgmt, hosts = ssh_config()
        del hosts['mgmt-1']['management_cidr']
        self.assertIn('management_cidr', ha_inventory_problem(mgmt, hosts))

    def test_vm_gateway_is_usable_and_not_a_management_address(self):
        for gateway in (None, '192.0.2.0', '198.51.100.1', '192.0.2.31', '192.0.2.255', '192.0.2.1/24'):
            with self.subTest(gateway=gateway):
                mgmt = pve_config()
                mgmt['vm']['gateway'] = gateway
                self.assertIn('mgmt.vm.gateway', ha_inventory_problem(mgmt))

    def test_two_literal_virtual_addresses_are_required(self):
        for field in ('vip', 'gateway_vip'):
            for value in (None, '', 123, False, {}, 'vip.example.test', '192.0.2.40/24', '2001:db8::40'):
                with self.subTest(field=field, value=value):
                    mgmt = pve_config()
                    mgmt[field] = value
                    self.assertIn(f'mgmt.{field}', ha_inventory_problem(mgmt))

    def test_virtual_addresses_cannot_overlap_each_other_nodes_or_route_gateway(self):
        for field, value, conflict in (('vip', '192.0.2.31', 'management address'),
                                       ('vip', '192.0.2.1', 'mgmt.vm.gateway'),
                                       ('gateway_vip', '192.0.2.40', 'mgmt.vip'),
                                       ('gateway_vip', '192.0.2.33', 'management address')):
            with self.subTest(field=field, value=value):
                mgmt = pve_config()
                mgmt[field] = value
                problem = ha_inventory_problem(mgmt)
                self.assertIn(f'mgmt.{field}', problem)
                self.assertIn(conflict, problem)

    def test_virtual_addresses_must_be_usable_on_the_management_subnet(self):
        for addr in ('198.51.100.40', '192.0.2.0', '192.0.2.255', '127.0.0.1', '224.0.0.1', '0.0.0.0'):
            with self.subTest(addr=addr):
                mgmt = pve_config()
                mgmt['vip'] = addr
                self.assertIn('mgmt.vip', ha_inventory_problem(mgmt))

    def test_named_reservations_include_cidr_and_inclusive_range_collisions(self):
        for selection in ('192.0.2.40', '192.0.2.32/28', '192.0.2.39-192.0.2.40', '192.0.2.40-192.0.2.45'):
            with self.subTest(selection=selection):
                self.assertIn('overlaps declared pool', ha_inventory_problem(pve_config(), reserved={'pool': selection}))
        self.assertEqual(ha_inventory_problem(pve_config(), reserved={'pool': '192.0.2.42-192.0.2.49'}), '')
        mgmt, hosts = ssh_config()
        self.assertIn('overlaps declared gateway', ha_inventory_problem(mgmt, hosts, {'gateway': '198.51.100.41'}))

    def test_bad_reservation_metadata_is_rejected_instead_of_silently_ignored(self):
        for reserved in ([], {'bad': None}, {'bad': 'not-a-range'}, {'bad': '192.0.2.42-192.0.2.41'},
                         {'bad': '192.0.2.41-2001:db8::42'}, {'': '192.0.2.42'}, {'bad': '192.0.2.41/28'}):
            with self.subTest(reserved=reserved):
                self.assertIn('reservation', ha_inventory_problem(pve_config(), reserved=reserved))

    def test_pve_node_names_are_hostname_labels_and_cannot_alias_by_case(self):
        for nodes in (['pve-a', 'PVE-A', 'pve-c'], ['node/bad', 'pve-b', 'pve-c'], ['..', 'pve-b', 'pve-c'],
                      ['node bad', 'pve-b', 'pve-c'], ['node\x00bad', 'pve-b', 'pve-c'],
                      ['node\nbad', 'pve-b', 'pve-c'], ['-node', 'pve-b', 'pve-c'],
                      ['x' * 64, 'pve-b', 'pve-c']):
            with self.subTest(nodes=nodes):
                mgmt = pve_config()
                mgmt['vm']['nodes'] = nodes
                self.assertIn('mgmt.vm.nodes', ha_inventory_problem(mgmt))
        mgmt = pve_config()
        mgmt['vm']['nodes'] = ['PVE-A', 'pve-2', 'pve3']
        self.assertEqual(ha_inventory_problem(mgmt), '')

    def test_ssh_host_names_and_opaque_labels_cannot_contain_control_characters(self):
        for char in ('\n', '\x00', '\x1b', '\u2028'):
            with self.subTest(char=char):
                mgmt, hosts = ssh_config()
                hosts['host' + char + '1'] = hosts.pop('mgmt-1')
                self.assertIn('three inventory management hosts', ha_inventory_problem(mgmt, hosts))
                mgmt, hosts = ssh_config()
                hosts['mgmt-1']['failure_domain'] = 'rack' + char + '1'
                self.assertIn('failure_domain', ha_inventory_problem(mgmt, hosts))
        mgmt, hosts = ssh_config()
        hosts['mgmt-1']['failure_domain'] = 'Rack A / Site 1'
        hosts['mgmt-2']['failure_domain'] = 'Rack a / Site 1'
        hosts['alias_1.example.test'] = hosts.pop('mgmt-1')
        self.assertEqual(ha_inventory_problem(mgmt, hosts), '')

    def test_this_network_range_is_not_a_management_subnet(self):
        mgmt = pve_config()
        mgmt['vm']['ips'] = [f'0.1.2.{i}/24' for i in (31, 32, 33)]
        mgmt['vm']['gateway'] = '0.1.2.1'
        mgmt.update(vip='0.1.2.40', gateway_vip='0.1.2.41')
        self.assertIn('mgmt.vm.ips', ha_inventory_problem(mgmt))

    def test_reservation_cidr_requires_an_ascii_numeric_prefix(self):
        for suffix in ('255.255.255.0', '0.0.0.255', '２４'):
            with self.subTest(suffix=suffix):
                self.assertIn('reservation', ha_inventory_problem(pve_config(), reserved={'pool': f'198.51.100.0/{suffix}'}))


    def test_database_checks_the_same_topology_before_scaling(self):
        check = FilterModule().filters()['pc_mgmt_ha_check']
        mgmt, hosts = ssh_config()
        mgmt['ha'] = 'database'
        self.assertEqual(check(mgmt, list(hosts), hosts), '')
        mgmt['reserved_addresses'] = {'private': mgmt['gateway_vip']}
        self.assertIn('overlaps declared private', check(mgmt, list(hosts), hosts))
        self.assertIn('three inventory', check(mgmt, list(hosts)[:2], hosts))


class ManagementStages(unittest.TestCase):
    def test_default_remains_off_and_stage_30_checks_members_before_the_edge(self):
        playbooks = INSTALLER / 'playbooks'
        with (playbooks / 'group_vars/all/defaults.yml').open() as f:
            self.assertEqual(yaml.safe_load(f)['pc_defaults']['mgmt']['ha'], 'off')
        with (playbooks / '30-mgmt-cluster.yml').open() as f:
            stage, edge = yaml.safe_load(f)
        guard = stage['pre_tasks'][0]['ansible.builtin.assert']
        # The filter wants three members that answer (test_management.py holds its cases).
        self.assertIn("pc_mgmt_ha_members_ready(lh.pc_mgmt_answers", guard['that'][1])
        self.assertEqual(edge['tasks'][0]['ansible.builtin.include_tasks'], 'tasks/mgmt-ha-edge.yml')


if __name__ == '__main__':
    unittest.main()
