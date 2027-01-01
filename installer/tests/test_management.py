#!/usr/bin/env python3
"""Offline management preflight, inventory election, bootstrap, k3s unit migration, and the upgrade of the RustFS VM."""
import configparser
import hashlib
import json
import os
import re
import shutil
import ssl
import subprocess
import sys
import tempfile
import threading
import unittest
import zipfile
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import yaml
from ansible.parsing.dataloader import DataLoader
from ansible.template import Templar

from test_programs import INSTALLER, PLAYBOOKS, script

sys.path.insert(0, str(INSTALLER / 'filter_plugins'))
from management import clock_problem, failure_domain_problem, k3s_options, legacy_flags, vm_disks


def ansible(directory, hosts, plays, *options, **variables):
    inventory = directory / 'hosts.yml'
    inventory.write_text(yaml.safe_dump({'mgmt': {'hosts': hosts}}, sort_keys=False))
    book = directory / 'test.yml'
    book.write_text(yaml.safe_dump(plays, sort_keys=False))
    (directory / 'vars.yml').write_text(yaml.safe_dump(variables))
    return subprocess.run([str(Path(sys.executable).with_name('ansible-playbook')), '-i', str(inventory),
                           '-e', '@' + str(directory / 'vars.yml'), *options, str(book)],
                          cwd=INSTALLER, capture_output=True, text=True,
                          env=dict(os.environ, ANSIBLE_CONFIG=str(INSTALLER / 'ansible.cfg'), PATH=str(directory) + ':' + os.environ['PATH']))


class Preflight(unittest.TestCase):
    def test_three_actual_nodes_and_independent_storage(self):
        fs = [{'storage': 'local-lvm', 'type': 'lvmthin'}, {'storage': 'pool', 'type': 'rbd'},
              {'storage': 'mount', 'type': 'dir', 'shared': 1}]
        vms = [{'node': n, 'stores': ['local-lvm']} for n in ['pve1', 'pve2', 'pve3']]
        self.assertEqual(failure_domain_problem(vms, fs, False), '')
        self.assertTrue(failure_domain_problem(vms[:1], fs, False))
        self.assertTrue(failure_domain_problem([vms[0], vms[0], vms[2]], fs, True))
        self.assertEqual(vm_disks({'scsi0': 'file=pool:vm-1,size=60G', 'ide2': 'other:cloudinit,media=cdrom'}), ['pool'])
        for shared in ('pool', 'mount'):
            vms[0]['stores'] = vms[1]['stores'] = [shared]
            self.assertIn('share ' + shared, failure_domain_problem(vms, fs, False))
            self.assertEqual(failure_domain_problem(vms, fs, True), '')
            self.assertIn('share ', failure_domain_problem(vms, fs, 'yes'))
        vms[1]['stores'] = []
        self.assertIn('cannot verify storage', failure_domain_problem(vms, fs, True))

    def test_preflight_reads_live_locations_and_disks_instead_of_inventory(self):
        rows = [{'type': 'qemu', 'vmid': 9001 + i, 'node': 'pve' + str(i + 1), 'pool': 'system'} for i in range(3)]
        disk = 'local-lvm:disk'
        reads = []

        class PVE(BaseHTTPRequestHandler):
            def do_GET(self):
                reads.append(self.path)
                if self.path == '/cluster/resources?type=vm':
                    data = rows
                elif any(self.path == f"/nodes/{vm['node']}/qemu/{vm['vmid']}/config" for vm in rows):
                    data = {'scsi0': disk} if disk else None  # what Proxmox answers for a VM that just moved away
                else:
                    self.send_error(404)
                    return
                self.send_response(200 if data else 500)
                self.send_header('Content-Type', 'application/json')
                self.end_headers()
                self.wfile.write(json.dumps({'data': data}).encode())

            def log_message(self, *args):
                pass

        with tempfile.TemporaryDirectory() as tmp, ThreadingHTTPServer(('127.0.0.1', 0), PVE) as server:
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            try:
                stage = [{'hosts': 'localhost', 'gather_facts': False, 'tasks': [
                    {'ansible.builtin.include_tasks': str(PLAYBOOKS / 'tasks/check-mgmt-domains.yml')}
                ]}]
                variables = dict(pc_api='http://127.0.0.1:' + str(server.server_port), pc_nodes=['pve1', 'pve2', 'pve3'],
                                 pc_storage_rows=[{'storage': 'local-lvm', 'type': 'lvmthin'}, {'storage': 'pool', 'type': 'rbd'}],
                                 pc={'pve': {'system_pool': 'system'}, 'mgmt': {'ha': 'off', 'placement': 'pve-vm', 'vm': {'vmid_base': 9001, 'servers': 3,
                                     'nodes': ['pve1', 'pve2', 'pve3'], 'storage': 'local-lvm', 'storage_redundant': False}}})
                for node, volume, warning in [('pve3', 'local-lvm:disk', ''), ('pve2', 'local-lvm:disk', 'different Proxmox nodes'),
                                              ('pve3', 'pool:disk', 'management VM disks share pool'),
                                              ('pve3', None, 'cannot verify storage for all management VM disks')]:
                    rows[-1]['node'], disk = node, volume
                    reads.clear()
                    result = ansible(Path(tmp), {}, stage, **variables)
                    out = result.stdout + result.stderr
                    self.assertEqual(result.returncode, 0, out)
                    self.assertIn(f'/nodes/{node}/qemu/9003/config', reads)
                    if warning:
                        self.assertIn(warning, " ".join(out.split()))
                    else:
                        self.assertNotIn('WARNING: Management HA', out)
                rows[-1]['pool'] = 'customer'
                result = ansible(Path(tmp), {}, stage, **variables)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn('VM ID 9003 is taken', ' '.join(result.stdout.split()))
            finally:
                server.shutdown()
                thread.join()

    def test_inventory_groups_keep_their_ssh_arguments(self):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            (d / 'group_vars').symlink_to(PLAYBOOKS / 'group_vars')
            site = d / 'site.yml'
            jump = '-o ProxyJump=bastion.example.com'
            site.write_text(yaml.safe_dump({g: {'hosts': {g + '1': {}}, 'vars': {'ansible_ssh_common_args': jump}}
                                            for g in ('mgmt', 'pve')}))
            result = ansible(d, {}, [{'hosts': 'localhost', 'gather_facts': False, 'tasks': [
                {'ansible.builtin.assert': {'that': ['hostvars.mgmt1.ansible_ssh_common_args == jump',
                                                    'hostvars.pve1.ansible_ssh_common_args == jump']}}
            ]}], '-i', str(site), jump=jump, proxcloud={'mgmt': {'placement': 'ssh'}})
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_installer_vms_use_site_keys_and_management_ssh_arguments(self):
        config = configparser.ConfigParser()
        config.read(INSTALLER / 'ansible.cfg')
        self.assertTrue(config.getboolean('defaults', 'host_key_checking', fallback=True))
        self.assertIn('StrictHostKeyChecking=accept-new', config['ssh_connection']['ssh_args'])
        variables = yaml.safe_load((PLAYBOOKS / 'group_vars/all/computed.yml').read_text())
        variables.update(pc_gen='/site/generated', pc={'mgmt': {'ssh_common_args': '-o Compression=no'}})
        templar = Templar(loader=DataLoader(), variables=variables)
        for book in ('tasks/mgmt-hosts.yml', '45-object-store.yml', '46-rustfs-upgrade.yml'):
            tasks = yaml.safe_load((PLAYBOOKS / book).read_text())
            host = next(t['ansible.builtin.add_host'] for t in tasks[0].get('tasks', tasks) if 'ansible.builtin.add_host' in t)
            self.assertEqual(templar.template(host['ansible_ssh_common_args']),
                             '-o UserKnownHostsFile=/site/generated/known_hosts -o Compression=no', book)

    def test_only_a_fresh_clone_resets_its_ssh_key(self):
        tasks = yaml.safe_load((PLAYBOOKS / 'tasks/clone-vm.yml').read_text())
        clone = next(t for t in tasks if t['name'] == 'Clone the template')
        # Run the real block with the API call and its wait replaced, in their original order.
        for i, task in enumerate(clone['block']):
            if 'pinned_uri' in task:
                clone['block'][i] = {'ansible.builtin.debug': {'msg': 'Clone started'}}
            elif 'ansible.builtin.include_tasks' in task:
                clone['block'][i] = {'ansible.builtin.fail': {'msg': 'Wait interrupted'}, 'when': 'interrupt'}
        with tempfile.TemporaryDirectory() as tmp:
            keys = Path(tmp, 'known_hosts')
            vm = {'ip': '192.0.2.30/24'}

            def run(status, interrupt=False):
                result = ansible(Path(tmp), {}, [{'hosts': 'localhost', 'gather_facts': False, 'tasks': [clone]}],
                                 vm=vm, pc_vm_known_hosts=str(keys), pc_vm_state={'status': status}, interrupt=interrupt)
                self.assertEqual(result.returncode, 2 if interrupt else 0, result.stdout + result.stderr)
                self.assertEqual('Clone started' in result.stdout, status == 404)
                if interrupt:
                    self.assertIn('Wait interrupted', result.stdout)

            run(404)  # First install, no key file yet.
            both = '192.0.2.30 ssh-ed25519 AAAA\n192.0.2.31 ssh-ed25519 AAAA\n'
            keys.write_text(both)
            run(200)
            self.assertEqual(keys.read_text(), both)
            run(404, interrupt=True)  # Proxmox completes the replacement after the wait fails.
            run(200)
            self.assertEqual(keys.read_text(), '192.0.2.31 ssh-ed25519 AAAA\n')

    def test_stage_25_touches_only_its_own_vms(self):
        """A guest that only has the number of a management VM, on any node, gets no write; a management VM that moved is found."""
        rows, names, writes = [], {}, []

        class PVE(BaseHTTPRequestHandler):
            def answer(self, data):
                self.send_response(200 if data else 500)
                self.send_header('Content-Type', 'application/json')
                self.end_headers()
                self.wfile.write(json.dumps({'data': data}).encode())

            def do_GET(self):
                vmid = self.path.split('/')[-2]
                if self.path.startswith('/cluster/resources'):
                    self.answer(rows)
                elif self.path.endswith('/config'):
                    name = names.get(vmid)
                    self.answer(name and {'name': name, 'scsi0': f'local-lvm:vm-{vmid}-disk-0,size=5G'})
                else:
                    self.answer({'status': 'stopped', 'exitstatus': 'OK'})

            def do_POST(self):
                writes.append(self.path)
                self.answer('UPID:1')

            do_PUT = do_POST

            def log_message(self, *args):
                pass

        stage = yaml.safe_load((PLAYBOOKS / '25-mgmt-vms.yml').read_text().replace('include_tasks: tasks/', 'include_tasks: %s/tasks/' % PLAYBOOKS))[0]
        stage['tasks'] = [t for t in stage['tasks'] if t.get('name') != 'Log in']
        with tempfile.TemporaryDirectory() as tmp, ThreadingHTTPServer(('127.0.0.1', 0), PVE) as server:
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            try:
                vm = dict(servers=1, vmid_base=9001, nodes=['pve1'], ips=['192.0.2.30/24'], gateway='192.0.2.1', nameserver='', user='debian',
                          storage='local-lvm', cores=2, memory=4096, disk=60, bridge='vmbr0', vlan=0, os='debian-13')
                (Path(tmp) / 'group_vars').symlink_to(PLAYBOOKS / 'group_vars')
                variables = dict(pc_gen=tmp, pc_pve_uri={}, pc_api='http://127.0.0.1:' + str(server.server_port), pc_nodes=['pve1', 'pve2'], pc_ssh_public_key='ssh-ed25519 AAAA',
                                 pc={'pve': {'system_pool': 'system'}, 'mgmt': {'placement': 'pve-vm', 'ssh_common_args': '', 'vm': vm}})
                for pool, name, said in [('customer', 'pc-mgmt-1', 'taken by a guest outside the pool'), ('system', 'other', 'is named other, not pc-mgmt-1'),
                                         ('system', 'pc-mgmt-1', '')]:
                    rows[:] = [{'type': 'qemu', 'vmid': 9001, 'node': 'pve2', 'pool': pool}]
                    names['9001'] = name
                    writes.clear()
                    result = ansible(Path(tmp), {}, [stage], **variables)
                    out = ' '.join((result.stdout + result.stderr).split())
                    self.assertEqual(result.returncode, 2 if said else 0, out)
                    self.assertIn(said, out)
                    # Its own clone without settings is an interrupted run: resized, configured and started where it is now.
                    self.assertEqual(writes, [] if said else ['/nodes/pve2/qemu/9001/' + w for w in ('resize', 'config', 'status/start')])
                # Three servers: the last one is judged before a template is built or the first one is written.
                vm.update(servers=3, ips=['192.0.2.%d/24' % i for i in (30, 31, 32)])
                rows[:] = [{'type': 'qemu', 'vmid': 9001 + i, 'node': 'pve%d' % (i + 1), 'pool': 'system'} for i in range(3)]
                names['9002'] = 'pc-mgmt-2'
                for name, nodes, said in [('other', 3, 'is named other, not pc-mgmt-3'), ('', 3, 'VM 9003 on pve3 could not be read'),
                                          ('', 2, '')]:  # its node is down: left alone, and no reason to stop
                    names['9003'] = name
                    writes.clear()
                    variables['pc_nodes'] = ['pve1', 'pve2', 'pve3'][:nodes]
                    result = ansible(Path(tmp), {}, [stage], **variables)
                    out = ' '.join((result.stdout + result.stderr).split())
                    self.assertEqual(result.returncode, 2 if said else 0, out)
                    self.assertIn(said, out)
                    self.assertEqual('TASK [Ensure a base template' in out, not said, out)
                    self.assertEqual(writes, [] if said else ['/nodes/pve%d/qemu/900%d/%s' % (i, i, w) for i in (1, 2)
                                                              for w in ('resize', 'config', 'status/start')])
            finally:
                server.shutdown()
                thread.join()

    def test_stage_25_reads_base_templates_from_a_proxmox_with_its_own_certificate(self):
        """The real images/build.py against a certificate this machine does not trust: pinned by preflight, or signed by pve.cluster_ca."""
        seen = []

        class PVE(BaseHTTPRequestHandler):
            def do_GET(self):
                seen.append(self.headers['Authorization'])
                body = json.dumps({'data': [{'type': 'qemu', 'vmid': 9100, 'name': 'pc-base-debian-13-pve1', 'template': 1}]}).encode()
                self.send_response(200)
                self.send_header('Content-Length', str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass

        stage = yaml.safe_load((PLAYBOOKS / '25-mgmt-vms.yml').read_text().replace('include_tasks: tasks/', 'include_tasks: %s/tasks/' % PLAYBOOKS))[0]
        names = [t.get('name') for t in stage['tasks']]
        last = names.index('Ensure a base template for each new VM')
        stage['tasks'] = stage['tasks'][last - 1:last + 1] + [{'ansible.builtin.debug': {'msg': "BASE={{ pc_bases.results[0].stdout }}"}}]
        with tempfile.TemporaryDirectory() as tmp, ThreadingHTTPServer(('127.0.0.1', 0), PVE) as server:
            d = Path(tmp)

            def openssl(*args):
                return subprocess.run(['openssl', *args], cwd=d, check=True, capture_output=True, text=True).stdout
            openssl('req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '2', '-subj', '/CN=Cluster CA', '-keyout', 'ca.key', '-out', 'ca.pem')
            openssl('req', '-newkey', 'rsa:2048', '-nodes', '-subj', '/CN=pve1', '-keyout', 'leaf.key', '-out', 'leaf.csr')
            openssl('x509', '-req', '-in', 'leaf.csr', '-CA', 'ca.pem', '-CAkey', 'ca.key', '-CAcreateserial', '-days', '2', '-out', 'leaf.pem')
            context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
            context.load_cert_chain(d / 'leaf.pem', d / 'leaf.key')
            server.socket = context.wrap_socket(server.socket, server_side=True)
            server.handle_error = lambda *a: None  # openssl s_client only reads the certificate
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            try:
                (d / 'token-packer').write_text('secret')
                pin = openssl('x509', '-in', 'leaf.pem', '-noout', '-fingerprint', '-sha256').split('=')[1]
                vm = dict(servers=1, vmid_base=9001, nodes=['pve1'], storage='local-lvm', bridge='vmbr0', vlan=0, os='debian-13')
                for ca, pinned, works in [(None, pin, True), ((d / 'ca.pem').read_text(), '', True), (None, 'AA:BB', False)]:
                    (d / 'pve-fingerprint').write_text(pinned)
                    (d / 'pve-ca.pem').unlink(missing_ok=True)
                    seen.clear()
                    result = ansible(d, {}, [stage], pc_gen=tmp, pc_pve_uri={'fingerprint': pinned}, pc_repo_root=str(INSTALLER.parent), pc_nodes=['pve1'], pc_import_storage='local',
                                     pc_mgmt_existing={}, pc={'pve': {'api_url': 'https://127.0.0.1:%d' % server.server_port, 'cluster_ca': ca},
                                                              'mgmt': {'placement': 'pve-vm', 'vm': vm}})
                    out = result.stdout + result.stderr
                    self.assertEqual(result.returncode, 0 if works else 2, out)
                    self.assertEqual('BASE=9100' in out, works, out)
                    self.assertEqual(seen, ['PVEAPIToken=images@pve!packer=secret'] if works else [])
            finally:
                server.shutdown()
                thread.join()

    def test_250_ms_bound_subtracts_ssh_time(self):
        hosts = ['a', 'b']
        for second, message in [((245, 250), ''), ((255, 265), 'more than'), ((245, 255), 'cannot verify')]:
            replies = {h: {'clock': [n * 10**6 for n in b]} for h, b in zip(hosts, [(0, 0), second])}
            result = clock_problem(hosts, replies)
            if message:
                self.assertIn(message, result)
            else:
                self.assertEqual(result, '')
        self.assertIn('not all', clock_problem(hosts, {'a': {'clock': [0, 0]}}))

    def test_unsynchronised_clocks_are_named_with_what_to_do(self):
        ready = {'state': 'ready', 'clock': [0, 0], 'synced': True}
        off = dict(ready, synced=False)
        self.assertEqual(clock_problem(['a', 'b'], {'a': ready, 'b': ready}), '')
        for hosts, replies in ((['a'], {'a': off}), (['a', 'b'], {'a': ready, 'b': off})):
            result = clock_problem(hosts, replies)
            self.assertIn('not synchronised on ' + hosts[-1], result)
            self.assertIn('ha-inventory.md, Time', result)
        # Stage 30 sets the time of an empty server, so it is not asked to be synchronised before.
        self.assertEqual(clock_problem(['a', 'b'], {'a': ready, 'b': dict(off, state='fresh')}), '')
        late = dict(ready, clock=[2 * 10**9] * 2)
        result = clock_problem(['a', 'b'], {'a': ready, 'b': late})
        self.assertIn('differ by more than', result)
        self.assertIn('ha-inventory.md, Time', result)

    def test_the_probe_reads_whether_the_clock_is_synchronised(self):
        probe = yaml.safe_load((PLAYBOOKS / 'mgmt-probe.yml').read_text())[0]
        probe.pop('become')
        probe['tasks'].append({'ansible.builtin.debug': {'msg': 'SYNCED={{ pc_mgmt_response.synced }}'}})
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            script(d / 'k3s', 'exit 0')
            for answer in ('yes', 'no'):
                script(d / 'timedatectl', 'echo ' + answer)
                result = ansible(d, {'a': {'ansible_connection': 'local'}}, [probe])
                self.assertIn('SYNCED=' + str(answer == 'yes'), result.stdout, result.stderr)

    def test_local_builds_need_a_single_server(self):
        stage = DataLoader().load_from_file(str(PLAYBOOKS / '00-preflight.yml'))[0]
        check = next(t for t in stage['tasks'] if t['name'] == 'Refuse local builds on several management servers')['ansible.builtin.assert']
        self.assertIn('images.build: false', check['fail_msg'])
        for placement, hosts, servers, build, allowed in [
                ('ssh', 3, 1, True, False), ('pve-vm', 0, 3, True, False), ('pve-vm', 1, 3, True, False),  # the last one grows
                ('ssh', 1, 1, True, True), ('ssh', 1, 3, True, True), ('pve-vm', 0, 1, True, True),
                ('ssh', 3, 1, False, True), ('pve-vm', 0, 3, False, True)]:
            with self.subTest(placement=placement, hosts=hosts, servers=servers, build=build):
                t = Templar(loader=DataLoader(), variables={
                    'groups': {'mgmt': ['m%d' % i for i in range(hosts)]} if hosts else {},
                    'pc': {'images': {'build': build}, 'mgmt': {'placement': placement, 'vm': {'servers': servers}}}})
                self.assertIs(t.template(check['that'] if '{{' in check['that'] else '{{ ' + check['that'] + ' }}'), allowed)

    def test_off_warns_and_on_refuses(self):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            for mode in ('off', 'database', 'on'):
                result = ansible(d, {}, [{'hosts': 'localhost', 'gather_facts': False, 'tasks': [
                    {'ansible.builtin.include_tasks': str(PLAYBOOKS / 'tasks/mgmt-ha-check.yml')}
                ]}], pc={'mgmt': {'ha': mode}}, problem='clock bound not met')
                self.assertEqual(result.returncode, 0 if mode == 'off' else 2, result.stdout + result.stderr)
                self.assertIn('WARNING:' if mode == 'off' else 'Management HA preflight:', result.stdout)


class Selection(unittest.TestCase):
    def test_rendered_inventory_selects_a_survivor_and_never_bootstraps_when_uncertain(self):
        local = {'ansible_connection': 'local', 'ansible_become': False}
        lost = {'ansible_host': '127.0.0.1', 'ansible_port': 1, 'ansible_ssh_timeout': 1}
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            stage = yaml.safe_load((PLAYBOOKS / '30-mgmt-cluster.yml').read_text())[0]
            # Test the real serial guard with the real probe. Do not run installers or systemd on the build machine.
            remember = [task for task in stage['tasks'] if task['name'] in (
                'Remember that this site has a management cluster', 'Record the successful bootstrap for the remaining batches')]
            stage['tasks'] = [{'ansible.builtin.debug': {
                'msg': 'ROLLOUT={{ inventory_hostname }} join={{ pc_k3s_join }} init={{ pc_k3s_bootstrap }}'}}] + remember
            probe = yaml.safe_load((PLAYBOOKS / 'mgmt-probe.yml').read_text())
            next(t for t in probe[-1]['tasks'] if t['name'] == 'Compare management host clocks')[
                'ansible.builtin.include_tasks'] = str(PLAYBOOKS / 'tasks/mgmt-ha-check.yml')
            chose = {'hosts': "{{ hostvars.localhost.pc_mgmt_target }}", 'gather_facts': False, 'tasks': [
                {'ansible.builtin.debug': {'msg': 'SELECTED={{ inventory_hostname }}'}}]}
            settings = dict(pc={'mgmt': {'ha': 'off', 'placement': 'ssh'}}, pc_gen=str(d))
            for hosts, ready, selected, rolls, init in [
                ({'one': local}, True, 'one', ['one'], False),
                ({'one': local}, False, 'one', ['one'], True),
                ({'one': local, 'two': local, 'three': local}, False, 'one', ['one', 'two', 'three'], True),
                ({'lost': lost, 'two': local, 'three': local}, True, 'two', ['two', 'three'], False),
                ({'lost': lost, 'two': local, 'three': local}, False, '', [], False),
            ]:
                with self.subTest(hosts=hosts, ready=ready):
                    (d / 'mgmt-cluster-initialized').unlink(missing_ok=True)
                    script(d / 'k3s', 'exit ' + ('0' if ready else '1'))
                    result = ansible(d, hosts, [*probe, stage, chose], **settings)
                    output = result.stdout + result.stderr
                    self.assertEqual(result.returncode, 0 if selected else 2, output)
                    self.assertEqual(re.findall(r'ROLLOUT=(\S+)', output), rolls, output)
                    if selected:
                        self.assertIn('SELECTED=' + selected, output)
                    else:
                        self.assertIn('Bootstrap is allowed only on a fresh site', output)
                    self.assertEqual(output.count('init=True'), int(init), output)
                    self.assertEqual(output.count('join=True'), len(rolls) - 1 if init else 0, output)
            (d / 'mgmt-cluster-initialized').touch()
            result = ansible(d, {'replacement': local}, [*probe, stage], **settings)
            self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
            self.assertNotIn('ROLLOUT=', result.stdout)

    def test_ha_replacement_requires_two_survivors_and_fresh_state_before_join(self):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            hosts = {f'pc-mgmt-{i}': {'ansible_connection': 'local'} for i in (1, 2, 3)}
            probe = yaml.safe_load((PLAYBOOKS / 'mgmt-probe.yml').read_text().replace('tasks/', str(PLAYBOOKS) + '/tasks/'))
            probe[0]['tasks'] = [{'ansible.builtin.set_fact': {'pc_mgmt_response': '{{ replies[inventory_hostname] | default({}) }}'}}]
            join = yaml.safe_load((PLAYBOOKS / '30-mgmt-cluster.yml').read_text())[0]
            join['tasks'] = [{'ansible.builtin.debug': {'msg': 'ROLLOUT={{ inventory_hostname }} seed={{ pc_k3s_seed }} join={{ pc_k3s_join }} init={{ pc_k3s_bootstrap }}'}}]
            scenarios = [
                # phase, placement, join opt-in, first host, second host, expected acceptance
                ('precreate', 'pve-vm', True, None, 'ready', True),
                ('precreate', 'pve-vm', False, None, 'ready', False),
                ('precreate', 'pve-vm', True, 'clash', 'ready', False),
                ('precreate', 'ssh', True, None, 'ready', False),
                ('precreate', 'ssh', True, 'fresh', 'ready', True),
                ('join', 'pve-vm', True, None, 'ready', False),
                ('join', 'pve-vm', True, 'fresh', 'ready', True),
                ('join', 'pve-vm', True, 'unsampled', 'ready', False),
                ('join', 'ssh', False, 'fresh', 'ready', False),
                ('join', 'ssh', True, 'configured', 'ready', False),
                ('join', 'ssh', True, 'member', 'ready', False),
                ('join', 'ssh', True, 'fresh', 'fresh', False),
                ('join', 'ssh', False, 'ready', 'ready', True),
            ]
            for phase, placement, opt_in, first, second, accepted in scenarios:
                with self.subTest(phase=phase, placement=placement, opt_in=opt_in, first=first, second=second):
                    replies = {host: {'state': state, 'clock': [0, 0]} for host, state in
                               zip(hosts, (first, second, 'ready')) if state not in (None, 'clash')}
                    if first == 'unsampled':
                        replies['pc-mgmt-1'] = {'state': 'fresh'}
                    settings = dict(pc={'mgmt': {'ha': 'on', 'placement': placement, 'vm': {'servers': 3, 'vmid_base': 9001}}},
                                    pc_gen=tmp, replies=replies, pc_mgmt_join=opt_in, pc_mgmt_before_create=(phase == 'precreate'),
                                    pc_mgmt_resources={'status': 200}, pc_mgmt_existing={9002: 'pve2', 9003: 'pve3'},
                                    pc_mgmt_foreign=[9001] if first == 'clash' else [], pc_nodes=['pve1', 'pve2', 'pve3'],
                                    pc_mgmt_domains=[{'node': 'pve' + str(i)} for i in (1, 2, 3)])
                    result = ansible(d, hosts, [*probe, *([join] if phase == 'join' else [])], **settings)
                    out = result.stdout + result.stderr
                    self.assertEqual(result.returncode, 0 if accepted else 2, out)
                    self.assertNotIn('init=True', out)
                    if accepted and phase == 'join' and first == 'fresh':
                        self.assertIn('ROLLOUT=pc-mgmt-1 seed=pc-mgmt-2 join=True init=False', out)
                    if not accepted:
                        self.assertNotIn('ROLLOUT=', out)


K3S = r'''D=$(dirname "$0")
case "$*" in
  --version) cat "$D/version-$HOST" ;;
  *"get --raw /version") echo "{\"gitVersion\": \"$(cat "$D/version-$HOST")\"}" ;;
  *--server=https://*) h=${*#*https://}; [ -e "$D/up-${h%%:*}" ] ;;
  *"get nodes"*) cat "$D/nodes" ;;
  *"get --raw /readyz") [ -e "$D/up-$HOST" ] ;;
esac
'''
# The installer script of k3s, as far as the stage sees it: a server of the pinned version that is up, with its unit.
CURL = r'''D=$(dirname "$0")
while [ "$1" != -o ]; do shift; done
cat > "$2" <<EOF
echo "\$HOST" >> "$D/installed"
echo "\$INSTALL_K3S_VERSION" > "$D/version-\$HOST"
touch "$D/up-\$HOST" "$D/up-"
grep -qs "^\$HOST " "$D/nodes" || echo "\$HOST \$HOST" >> "$D/nodes"
mkdir -p "$D/\$HOST/etc/systemd/system" "$D/\$HOST/var/lib/rancher/k3s/server/db/etcd/member"
echo secret > "$D/\$HOST/var/lib/rancher/k3s/server/node-token"
printf '[Service]\nExecStart=/usr/local/bin/k3s server\n' > "$D/\$HOST/etc/systemd/system/k3s.service"
EOF
'''


class Rollout(unittest.TestCase):
    """The real tasks of stage 30 on three servers of this machine, each with its own /etc and /var/lib in a directory."""

    def test_a_restart_waits_for_the_quorum_and_a_second_run_changes_nothing(self):
        local = {'ansible_connection': 'local', 'ansible_become': False}
        lost = {'ansible_host': '127.0.0.1', 'ansible_port': 1, 'ansible_ssh_timeout': 1}
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)

            def own(book):  # as JSON, where a template is always inside quotes
                text = json.dumps(yaml.safe_load((PLAYBOOKS / book).read_text())).replace('/var/lib/rancher/k3s/server/node-token', tmp + '/{{ pc_k3s_seed }}/var/lib/rancher/k3s/server/node-token')
                return re.sub(r'(?<![\w}])/(etc|var/lib)/', tmp + r'/{{ inventory_hostname }}/\1/', text)
            (d / 'k3s-config.yml').write_text(own('tasks/k3s-config.yml'))
            stage = json.loads(own('30-mgmt-cluster.yml').replace('tasks/k3s-config.yml', tmp + '/k3s-config.yml'))[0]
            stage['tasks'] = [t for t in stage['tasks'] if t['name'] != 'Let the processes of one container signal each other']
            stage['environment'] = {'HOST': '{{ inventory_hostname }}'}
            for task in stage['tasks']:
                if unit := task.pop('ansible.builtin.systemd_service', None):
                    task['ansible.builtin.debug'] = {'msg': 'RESTARTED={{ inventory_hostname }}' if 'state' in unit else 'reloaded'}
            probe = yaml.safe_load((PLAYBOOKS / 'mgmt-probe.yml').read_text().replace('tasks/', str(PLAYBOOKS) + '/tasks/'))
            script(d / 'k3s', K3S)
            script(d / 'curl', CURL)
            subprocess.run([d / 'curl', '-o', d / 'install.sh'], check=True)
            digest = hashlib.sha256((d / 'install.sh').read_bytes()).hexdigest()

            def run(version, args='', down=(), **more):
                (d / 'installed').write_text('')
                for h in down:
                    (d / ('up-' + h)).unlink()
                result = ansible(d, {h: lost if h in down else local for h in ('one', 'two', 'three')}, [*probe, stage], pc_gen=tmp,
                                 pc_ver={'k3s': version, 'k3s_install_sha256': digest}, pc_local_registry='',
                                 pc={'images': {'build': False}, 'mgmt': {'ha': 'off', 'placement': 'ssh', 'k3s_extra_args': args}}, **more)
                for h in down:
                    (d / ('up-' + h)).touch()
                out = result.stdout + result.stderr
                self.assertEqual(result.returncode, 0, out)
                conf = {h: (d / h / 'etc/rancher/k3s/config.yaml.d/90-proxcloud.yaml').read_bytes() for h in ('one', 'two', 'three')}
                return (d / 'installed').read_text().split(), re.findall(r'RESTARTED=(\w+)', out), conf, ' '.join(out.split())

            every = ['one', 'two', 'three']
            installed, restarted, first, out = run('v1')
            self.assertEqual((installed, restarted), (every, []), out)
            installed, restarted, conf, out = run('v1')
            self.assertEqual((installed, restarted, conf), ([], [], first), out)  # started and joined servers alike
            # One of three is down. A new version and a new setting both wait: a second one down is no quorum.
            for version, args in (('v2', ''), ('v1', '--kubelet-arg=a=1')):
                installed, restarted, _, out = run(version, args, down=['one'])
                self.assertEqual((installed, restarted, out.count('2 of 3 etcd members are ready')), ([], [], 2), out)
            # Back again: what waited is done, one after the other.
            installed, restarted, _, out = run('v1', '--kubelet-arg=a=1')
            self.assertEqual((installed, restarted), ([], every), out)
            self.assertEqual(run('v2', '--kubelet-arg=a=1')[:2], (every, []))
            # The first server failed after its restart: it still answers over SSH, and the next one is not touched.
            (d / 'up-one').unlink()
            installed, restarted, _, out = run('v3', '--kubelet-arg=a=1')
            self.assertEqual((installed, restarted), ([], []), out)
            # It is gone for good. Without its Node the other two still cannot lose one, and the warning says what helps.
            (d / 'up-one').touch()
            (d / 'nodes').write_text('two two\nthree three\n')
            installed, restarted, _, out = run('v3', '--kubelet-arg=a=1', down=['one'])
            self.assertEqual((installed, restarted, out.count('2 of 2 etcd members are ready')), ([], [], 2), out)
            self.assertIn('put an empty server in its place', out)
            self.assertNotIn('or remove the Node', out)
            # An empty server in its place joins, and the others follow.
            shutil.rmtree(d / 'one')
            for name in ('up-one', 'version-one'):
                (d / name).unlink()
            installed, restarted, _, out = run('v3', '--kubelet-arg=a=1', pc_mgmt_answers={
                'one': {'state': 'fresh'}, 'two': {'state': 'ready'}, 'three': {'state': 'ready'}})
            self.assertEqual((installed, restarted), (every, []), out)


class ServicesKubeconfig(unittest.TestCase):
    def test_the_selected_server_gets_it_in_every_stage_that_starts_with_it(self):
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            script(d / 'k3s', 'echo a3ViZQ==\n')
            (d / 'role.yml').write_text((PLAYBOOKS / 'tasks/services-kubeconfig.yml').read_text().replace('/root/', tmp + '/'))
            result = ansible(d, {'other': {'ansible_connection': 'local'}}, [{'hosts': 'mgmt', 'gather_facts': False, 'tasks': [
                {'ansible.builtin.include_tasks': str(d / 'role.yml')}]}])
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertEqual((d / 'services.kubeconfig').read_text(), 'kube')
            # No services cluster yet, or no k3s: --check skipped what makes them, so it goes on at once. A real run waits and fails.
            (d / 'role.yml').write_text((d / 'role.yml').read_text().replace('delay: 20', 'delay: 0'))
            for answer in ('exit 1', 'exit 0'):
                script(d / 'k3s', 'echo x >> %s/asked; %s\n' % (tmp, answer))
                for options, code, asked in ((['--check'], 0, 1), ([], 2, 3)):
                    (d / 'asked').write_text('')
                    result = ansible(d, {'other': {'ansible_connection': 'local'}}, [{'hosts': 'mgmt', 'gather_facts': False, 'tasks': [
                        {'ansible.builtin.include_tasks': str(d / 'role.yml'), 'vars': {'services_kubeconfig_retries': 2}}]}], *options)
                    self.assertEqual(result.returncode, code, result.stdout + result.stderr)
                    self.assertEqual((d / 'asked').read_text().count('x'), asked)
                    self.assertEqual((d / 'services.kubeconfig').read_text(), 'kube')
        # make upgrade has no stage 50. The registry and the entry follow stage 55 on the same server.
        for stage, use in (('47-backup-key.yml', 'KUBECONFIG: /root/services.kubeconfig'),
                           ('55-sandbox-cluster.yml', '{{ kc }}'), ('60-register.yml', 'KUBECONFIG=/root/services.kubeconfig')):
            text = (PLAYBOOKS / stage).read_text()
            self.assertLess(0, text.find('include_tasks: tasks/services-kubeconfig.yml'))
            self.assertLess(text.find('include_tasks: tasks/services-kubeconfig.yml'), text.index(use), stage)


class RustFSUpgrade(unittest.TestCase):
    """The real plays of stage 46 against a Proxmox of this test, with the programs of the VM in a directory."""

    def setUp(self):
        tmp = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, tmp)
        d = Path(tmp)
        log = d / 'log'

        class PVE(BaseHTTPRequestHandler):
            def answer(self, data):
                self.send_response(200)
                self.send_header('Content-Type', 'application/json')
                self.end_headers()
                self.wfile.write(json.dumps({'data': data}).encode())

            def do_GET(self):
                self.answer([{'name': 'pc-rustfs-upgrade'}] if self.path.endswith('/snapshot') else {'status': 'stopped', 'exitstatus': 'OK'})

            def do_POST(self):
                with log.open('a') as f:
                    f.write(self.command + ' ' + self.path.removeprefix('/nodes/pve1/qemu/9020/') + '\n')
                self.answer('UPID:pve1:1')

            do_DELETE = do_POST

            def log_message(self, *args):
                pass

        text = json.dumps(yaml.safe_load((PLAYBOOKS / '46-rustfs-upgrade.yml').read_text())[1:])
        for old, new in (('/usr/local/bin/', tmp + '/bin/'), ('/run/pc-', tmp + '/pc-'), ('tasks/pve-wait', str(PLAYBOOKS) + '/tasks/pve-wait')):
            text = text.replace(old, new)
        plays = json.loads(text)

        def walk(tasks):
            for task in tasks:
                walk(task.get('block', []))
                if unit := task.pop('ansible.builtin.systemd_service', None):
                    task['ansible.builtin.shell'] = 'echo %s >> %s' % (unit['state'], log)
                if task.pop('ansible.builtin.wait_for', None):
                    task['ansible.builtin.command'] = 'test ! -e %s/broken' % tmp
        for play in plays:
            walk(play['tasks'])
            play['tasks'] = [t for t in play['tasks'] if 'ansible.builtin.script' not in t]
        vm = {'hosts': 'localhost', 'gather_facts': False, 'tasks': [{'ansible.builtin.add_host': {
            'name': 'pc-rustfs', 'groups': 'rustfs', 'ansible_connection': 'local', 'ansible_become': False}}]}
        (d / 'bin').mkdir()
        script(d / 'bin/rustfs', 'echo rustfs 1.0.3\n')
        with zipfile.ZipFile(d / 'release.zip', 'w') as z:
            z.writestr('rustfs', '#!/bin/sh\necho rustfs 1.0.4\n')
        digest = hashlib.sha256((d / 'release.zip').read_bytes()).hexdigest()
        script(d / 'curl', 'while [ "$1" != -fsSLo ]; do shift; done\ncd "$(dirname "$0")"\n[ ! -e offline ] || exit 22\n'
               # With "overlap", two runs that both read the old version: the second gets its archive after the first has ended.
               'n=0\nif [ -e overlap ] && mkdir first 2>/dev/null; then while [ ! -e second ] && [ $((n += 1)) -lt 100 ]; do sleep .1; done\n'
               'elif [ -e overlap ]; then touch second; until grep -q started log || [ $((n += 1)) -ge 300 ]; do sleep .1; done; fi\n'
               'cp release.zip "$OLDPWD/$2"\n')
        script(d / 'unzip', 'exec python3 -m zipfile -e "$2" .\n')
        (d / 'bin/rustfs.new').mkdir()  # not of this play
        (d / 'bin/rustfs.new/mine').touch()
        server = ThreadingHTTPServer(('127.0.0.1', 0), PVE)
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        threading.Thread(target=server.serve_forever, daemon=True).start()

        def run(works, **more):
            log.write_text('')
            result = ansible(d, {}, [vm, *plays], pc_pve_uri={}, pc_api='http://127.0.0.1:%d' % server.server_port, pc_nodes=['pve1'],
                             pc_site_dir=tmp, pc={'object_store': {'vm': {'node': '', 'vmid': 9020}}},
                             pc_ver={'rustfs': '1.0.4', 'rustfs_sha256': {'1.0.4': digest, '1.0.5': '0' * 64, '1.0.4-rc.2': digest}}, **more)
            self.assertEqual(result.returncode == 0, works, result.stdout + result.stderr)
            return log.read_text().splitlines(), subprocess.check_output([d / 'bin/rustfs'], text=True).split()[1]
        self.d, self.log, self.vm, self.plays, self.ansible = d, log, vm, plays, run

    def test_nothing_stops_before_the_download_and_a_retry_keeps_the_snapshot(self):
        d, run = self.d, self.ansible
        (d / 'offline').touch()
        self.assertEqual(run(False), ([], '1.0.3'))
        (d / 'offline').unlink()
        self.assertEqual(run(False, pc_rustfs_version='1.0.5'), ([], '1.0.3'))  # not the pinned archive
        self.assertEqual(run(False, pc_rustfs_version='1.0.6'), ([], '1.0.3'))  # no digest in versions.yml
        lock = d / 'pc-rustfs-upgrade'
        self.assertFalse(lock.is_symlink())
        lock.symlink_to('other:/site')  # a run from another installer host
        for rollback in (False, True):
            self.assertEqual(run(False, pc_rustfs_rollback=rollback), ([], '1.0.3'))
            self.assertEqual(os.readlink(lock), 'other:/site')
        lock.unlink()
        lock.symlink_to('%s:%s' % (os.uname().nodename, d))  # left by a run from here that was cut off
        self.assertEqual(run(False, pc_rustfs_version='1.0.4-rc.2'), ([], '1.0.3'))  # the archive holds another version
        self.assertEqual(sorted(p.name for p in (d / 'bin').iterdir()), ['rustfs', 'rustfs.new'])
        script(d / 'bin/rustfs', 'echo rustfs 1.0.4-rc.1\n')  # not the wanted version, which its name contains
        (d / 'broken').touch()
        self.assertEqual(run(False), (['stopped', 'DELETE snapshot/pc-rustfs-upgrade', 'POST snapshot', 'started'], '1.0.4'))
        self.assertEqual(run(False), (['started'], '1.0.4'))
        (d / 'broken').unlink()
        self.assertEqual(run(True), (['started'], '1.0.4'))
        self.assertEqual(sorted(p.name for p in (d / 'bin').iterdir()), ['rustfs', 'rustfs.new'])
        self.assertTrue((d / 'bin/rustfs.new/mine').exists())
        self.assertFalse(lock.is_symlink())

    def test_two_upgrades_at_the_same_time_take_one_snapshot(self):
        d, log, tmp = self.d, self.log, str(self.d)
        script(d / 'bin/rustfs', 'echo rustfs 1.0.4\n')
        self.ansible(True)  # writes the files that the two runs of `make` use
        script(d / 'bin/rustfs', 'echo rustfs 1.0.3\n')
        log.write_text('')
        (d / 'overlap').touch()
        playbook = Path(sys.executable).with_name('ansible-playbook')
        script(d / 'playbook', 'exec "%s" -i "%s/hosts.yml" -e "@%s/vars.yml" "%s/test.yml"\n' % (playbook, tmp, tmp, tmp))
        runs = [subprocess.Popen(['make', '-s', '-C', str(INSTALLER), '-o', str(playbook), 'VENV=' + str(playbook.parents[1]), 'INVENTORY=' + tmp,
                                  'PLAYBOOK=ANSIBLE_CONFIG=%s/ansible.cfg %s/playbook' % (INSTALLER, tmp), 'rustfs-upgrade'], stdout=subprocess.PIPE,
                                 stderr=subprocess.STDOUT, text=True, env=dict(os.environ, PATH=tmp + ':' + os.environ['PATH'])) for _ in range(2)]
        for one in runs:
            out = one.communicate(timeout=100)[0]
            self.assertEqual(one.returncode, 0, out)
        self.assertEqual(log.read_text().splitlines(), ['stopped', 'DELETE snapshot/pc-rustfs-upgrade', 'POST snapshot', 'started', 'started'])

    def test_a_vm_that_does_not_answer_is_rolled_back_and_not_upgraded(self):
        run, vm, plays = self.ansible, self.vm, self.plays
        self.assertEqual(run(True, pc_rustfs_rollback=True)[0], ['POST snapshot/pc-rustfs-upgrade/rollback', 'started'])
        vm['tasks'][0]['ansible.builtin.add_host'].update(ansible_connection='ssh', ansible_host='127.0.0.1', ansible_port=1)
        del plays[2:]
        self.assertEqual(run(True, pc_rustfs_rollback=True)[0], ['POST snapshot/pc-rustfs-upgrade/rollback'])
        self.assertEqual(run(False)[0], [])

    def test_the_install_compares_the_whole_version(self):
        plays = DataLoader().load_from_file(str(PLAYBOOKS / '45-object-store.yml'))
        when = next(t for p in plays for t in p['tasks'] if t['name'] == 'Install the pinned binary')['when']
        for have, installs in (('', True), ('rustfs 1.0.4-rc.1\nbuild time   : x', True), ('rustfs 1.0.4\nbuild time   : x', False)):
            t = Templar(loader=DataLoader(), variables={'version': '1.0.4', 'pc_rustfs_have': {'stdout': have}})
            self.assertIs(t.template('{{ ' + when + ' }}'), installs, have)


class Config(unittest.TestCase):
    def test_legacy_flags_and_config_changes(self):
        legacy = "[Service]\nExecStart=/usr/local/bin/k3s \\\n    server \\\n        '--server' \\\n        'https://old:6443' \\\n        '--token=secret' \\\n        '--write-kubeconfig-mode' \\\n        '600' \\\n        '--tls-san=192.0.2.2' \\\n        '--kubelet-arg=foo=one two' \\\n        '--kubelet-arg=bar=1'\nRestart=always\n"
        options = "--kubelet-arg 'foo=one two' --kubelet-arg=bar=1"
        self.assertEqual(legacy_flags(legacy), k3s_options(options, '192.0.2.2'))
        with tempfile.TemporaryDirectory() as tmp:
            d = Path(tmp)
            p = d / 'etc/systemd/system/k3s.service'
            p.parent.mkdir(parents=True)
            p.write_text(legacy)
            conf = d / 'etc/rancher/k3s/config.yaml.d/90-proxcloud.yaml'
            pending = d / 'etc/rancher/k3s/.proxcloud-restart'
            role = d / 'role.yml'
            role.write_text((PLAYBOOKS / 'tasks/k3s-config.yml').read_text().replace('/etc/', str(d) + '/etc/'))
            hosts = {'node': {'ansible_connection': 'local', 'ansible_host': '192.0.2.2'}}
            for args, restart in ((options, False), (options, False), (options + ' --kubelet-arg=baz=2', True)):
                result = ansible(d, hosts, [{'hosts': 'mgmt', 'gather_facts': False, 'tasks': [
                    {'ansible.builtin.include_tasks': str(role)}]}], pc={'mgmt': {'k3s_extra_args': args}},
                    pc_k3s_join=False, pc_k3s_bootstrap=False, pc_k3s_seed='node')
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertEqual(yaml.safe_load(conf.read_text()), k3s_options(args, '192.0.2.2'))
                self.assertEqual(conf.stat().st_mode & 0o777, 0o600)
                self.assertEqual(p.read_text(), '[Service]\nExecStart=/usr/local/bin/k3s server\nRestart=always\n')
                self.assertEqual(pending.exists(), restart)


if __name__ == '__main__':
    unittest.main()
