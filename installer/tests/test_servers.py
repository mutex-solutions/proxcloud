"""One real playbook round with fake programs, plus interruption and failure boundaries."""
import contextlib
import fcntl
import io
import json
import os
import subprocess
import sys
import time
import unittest
from pathlib import Path
from unittest.mock import patch

import yaml

from test_add_node import INSTALLER, SERVER, Site

sys.path.insert(0, str(INSTALLER))
import servers
from filter_plugins.servers import inventory, next_server


class Servers(Site):
    def setUp(self):
        super().setUp()
        t = self.site
        self.pending = self.gen / 'server-next.json'
        self.entry = self.gen / 'server-next.yml'
        self.added = t / 'servers.yml'
        for name in ('mgmt-hosts.yml', 'mgmt-probe.yml'):
            (self.books / name).symlink_to(INSTALLER / 'playbooks' / name)
        self.tool('k3s', 'echo ready')
        self.tool('pgrep', 'exit 1')
        self.tool('timedatectl', 'echo yes')
        self.tool('hostname', 'echo pve2')
        self.tool('ip', 'echo "2: eth0 inet 192.0.2.2/24"')
        self.tool('findmnt', 'echo /dev/mapper/pve-root')
        self.tool('lsblk', 'echo "disk /dev/sda"')
        self.tool('udevadm', 'echo ID_SERIAL_SHORT=disk-2')
        self.tool('apt-get', 'echo apt >> "$SITE/calls"')
        self.tool('dpkg-query', 'echo 9.2.1')
        self.tool('uname', 'echo 1-pve')
        self.tool('ssh-keygen', 'echo "ssh-ed25519 TESTKEY"')
        for d in ('node', 'etc/apt', 'sys/class/net/eth0', 'boot'):
            (t / d).mkdir(parents=True)
        (t / 'etc/apt/sources.list').write_text('test\n')
        (t / 'boot/vmlinuz-1-pve').touch()
        (t / 'sys/class/net/eth0/address').write_text(self.host['data_mac'])
        (t / 'host.pub').write_text('ssh-ed25519 MEMBER\n')
        book = (INSTALLER / 'playbooks/72-servers.yml').read_text()
        book = (book.replace('http://{{ pc_ip.stdout }}:8080', self.url)
                .replace('cat /sys/class/dmi/id/product_serial', 'sh -c \'echo contact >> "$SITE/calls"; echo SERIAL\'')
                .replace('/sys/class/net', str(t / 'sys/class/net')).replace('pc_etc_pve: /etc/pve', f'pc_etc_pve: {t}')
                .replace('/run/lock', str(t)).replace('delay: 2', 'delay: 0')
                .replace('cd /\n', 'cd "$SITE"\n').replace('/boot/vmlinuz', str(t / 'boot/vmlinuz'))
                .replace('member_ssh: /root/.ssh', f'member_ssh: {t}/member')
                .replace('node_ssh: /root/.ssh', f'node_ssh: {t}/node')
                .replace('/etc/ssh/ssh_host_ed25519_key.pub', str(t / 'host.pub')))
        (self.books / '72-servers.yml').write_text(book)
        self.enterContext(patch.object(servers, 'HERE', t))
        self.enterContext(patch.dict(os.environ, self.env))

    def tick(self, code=0):
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            result = servers.main(self.site)
        self.assertNotIn('hidden-', out.getvalue())
        self.assertEqual(self.authorized.read_text(), 'keep this line\n')
        self.assertEqual(result, code, out.getvalue())
        return out.getvalue()

    def test_round(self):
        # The installed address normally lives on a bridge, not directly on the card.
        net = self.site / 'sys/class/net'
        for path in ('vmbr0/bridge', 'vmbr0/brif/eth0', 'vmbr0/brif/tap0', 'eth0/device'):
            (net / path).mkdir(parents=True)
        self.tool('ip', 'echo "3: vmbr0 inet 192.0.2.2/24"')
        self.tool('findmnt', 'echo rpool/ROOT/pve-1')
        self.tool('zpool', 'if [ "$1" = status ]; then test "$3" = rpool; echo "  /dev/sda3 ONLINE"; fi')
        self.tool('lsblk', 'test "$4" = /dev/sda3; echo "part /dev/sda3"; echo "disk /dev/sda"')
        self.assertIn('TASK [Join the cluster]', self.tick())
        self.assertEqual(self.calls.read_text().splitlines(), [
            'hosts', 'join', 'contact', 'apt', 'apt', 'pvecm add 192.0.2.1 --use_ssh --link0 192.0.2.2',
            'pvecm status', 'pvesh set /nodes/pve2/firewall/options --nftables 1',
            'ha crm-command node-maintenance enable pve2', 'sdn', 'pvecm updatecerts', 'test', 'hosts', 'open',
            'ha crm-command node-maintenance disable pve2'])
        self.assertEqual(yaml.safe_load(self.added.read_text()), inventory(SERVER))
        self.assertFalse(self.pending.exists() or self.entry.exists())

    def test_idle_and_off(self):
        self.host = None
        for self.fail_at in ('', 'off'):
            self.assertEqual(len(self.tick().splitlines()), 1)
        self.assertEqual(self.calls.read_text().splitlines(), ['hosts', 'hosts'])
        self.assertFalse(self.pending.exists() or self.entry.exists() or self.added.exists())

    def test_resume_open_and_stopped(self):
        self.pending.write_text(json.dumps(dict(self.host, member='pve1')))
        self.entry.touch()
        self.host['state'] = 'stopped'
        self.assertEqual(self.tick(), 'No server to join.\n')
        self.assertTrue(self.entry.exists() and self.pending.exists())
        self.host['state'] = 'open'
        self.cluster.write_text((self.site / 'joined').read_text())
        self.tick()
        self.assertEqual(self.calls.read_text().splitlines(), ['hosts', 'hosts', 'ha crm-command node-maintenance disable pve2'])
        self.assertFalse(self.entry.exists() or self.pending.exists())

    def test_cancelled_or_gone(self):
        for self.host in (dict(SERVER, state='cancelled'), None):
            self.pending.write_text(json.dumps(dict(SERVER, member='pve1')))
            self.authorized.write_text('keep this line\nssh-rsa TESTKEY proxcloud-join-pve2\n')
            self.entry.touch()
            self.tick()
            self.assertFalse(self.entry.exists() or self.pending.exists())

    def test_cancelled_after_member_leaves_inventory(self):
        self.host['state'] = 'cancelled'
        self.pending.write_text(json.dumps(dict(SERVER, member='retired-member')))
        self.authorized.write_text('keep this line\nssh-rsa TESTKEY proxcloud-join-pve2\n')
        self.entry.touch()
        self.tick()
        self.assertFalse(self.entry.exists() or self.pending.exists())

    def test_resume_join_after_member_leaves_inventory(self):
        self.host['state'] = 'joining'
        self.pending.write_text(json.dumps(dict(self.host, member='retired-member')))
        self.authorized.write_text('keep this line\nssh-rsa OLDKEY proxcloud-join-pve2\n')
        self.entry.write_text(yaml.safe_dump(inventory(self.host)))
        self.tool('apt-get', 'test "$(wc -l < "$SITE/member/authorized_keys")" = 1; echo apt >> "$SITE/calls"')
        self.tick()
        self.assertEqual(self.host['state'], 'open')
        self.assertFalse(self.entry.exists() or self.pending.exists())

    def test_cancelled_after_settled_join(self):
        (self.site / 'fail-add').touch()
        self.tick(1)
        self.assertTrue(json.loads(self.pending.read_text())['join_settled'])
        # The original member still belongs to the cluster, but is no longer in the installer inventory.
        hosts = self.site / 'hosts.yml'
        original = yaml.safe_load(hosts.read_text())
        original['all']['children']['pve']['hosts'] = {'pve3': {}}
        hosts.write_text(yaml.safe_dump(original))
        self.host['state'] = 'cancelled'
        self.tick()
        self.assertFalse(self.entry.exists() or self.pending.exists())

    def test_interrupted_join_does_not_switch_while_original_is_a_member(self):
        self.members.append(dict(type='node', name='unreachable-member', ip='192.0.2.3'))
        self.cluster.write_text(json.dumps(self.members))
        self.pending.write_text(json.dumps(dict(SERVER, member='unreachable-member')))
        self.entry.touch()
        for state in ('cancelled', 'joining'):
            with self.subTest(state=state):
                self.host['state'] = state
                self.assertIn('Cannot verify a member for cleanup', self.tick(1))
                self.assertEqual(self.host['state'], state)
                self.assertTrue(self.entry.exists())
                self.assertEqual(json.loads(self.pending.read_text())['member'], 'unreachable-member')

    def test_busy(self):
        with (self.gen / 'servers.lock').open('a') as lock:
            fcntl.flock(lock, fcntl.LOCK_EX)
            self.tick()
        self.assertEqual(self.calls.read_text(), '')

    def test_conflicts_even_when_other_inventory_overrides_address(self):
        conflict = inventory(dict(self.host, address='192.0.2.9'))
        for inventories in (({}, conflict), (conflict, inventory(self.host))):
            self.assertEqual(next_server([self.host], {}, {'pve': ['pve1'], 'all': []}, {}, *inventories),
                             {'inventory_error': 'Another address in the inventory for pve2'})
        self.added.write_text(yaml.safe_dump(conflict))
        self.assertIn('next failed: Another address in the inventory for pve2', self.tick(1))
        self.assertEqual(self.calls.read_text().splitlines(), ['hosts'])

    def test_removed_open_node_is_not_published_again(self):
        self.host['state'] = 'open'
        self.pending.write_text(json.dumps(dict(self.host, member='pve1')))
        self.assertIn('pve2 is no longer a member at the enrolled address', self.tick(1))
        self.assertFalse(self.added.exists())
        self.assertNotIn('ha ', self.calls.read_text())

    def test_prepare_failure_guidance_does_not_show_package_credentials(self):
        self.tool('apt-get', 'printf "%s\\n" "E: Could not fetch https://user:hidden-password@example.invalid/repo" >&2; exit 1')
        self.tick(1)
        self.assertIn('output hidden; check apt-get update and apt-cache policy pve-manager', self.reason)
        self.assertNotIn('example.invalid', self.reason)

        self.host['state'] = 'joining'
        book = self.books / '72-servers.yml'
        book.write_text(book.read_text().replace('ansible.builtin.wait_for_connection: {timeout: 600}',
                                                'ansible.builtin.fail: {msg: REMOTE HOST IDENTIFICATION HAS CHANGED!}'))
        self.tick(1)
        self.assertIn('verify the new key before running ssh-keygen -R ADDRESS', self.reason)

    def test_differences_and_version(self):
        # Run just prepare, changing a single field each time.
        self.entry.write_text(yaml.safe_dump(inventory(self.host)))
        for field, task in [('serial', 'chassis'), ('data_mac', 'card'), ('root_disk', 'disk'),
                            ('node', 'host name'), ('cluster', 'foreign'), ('guests', 'guests'), ('version', 'Upgrade')]:
            with self.subTest(field=field):
                host = dict(self.host, member='pve1')
                if field in host and field != 'node':
                    host[field] = 'other'
                self.pending.write_text(json.dumps(host))
                self.tool('hostname', 'echo other' if field == 'node' else 'echo pve2')
                if field == 'cluster':
                    (self.site / 'corosync.conf').touch()
                else:
                    (self.site / 'corosync.conf').unlink(missing_ok=True)
                if field == 'guests':
                    self.tool('pvesh', '''case "$*" in *cluster*) cat "$SITE/cluster";; *) echo '[{}]';; esac''')
                if field == 'version':
                    self.tool('pvesh', '''case "$*" in *cluster*) cat "$SITE/cluster";; *) echo '[]';; esac''')
                    self.tool('apt-get', 'echo hidden-secret; exit 1')
                with contextlib.redirect_stdout(io.StringIO()) as out, self.assertRaisesRegex(RuntimeError, task):
                    servers.play(self.site, 'prepare', host)
                self.assertNotIn('hidden-', out.getvalue())
        self.assertNotIn('pvecm', self.calls.read_text())
        self.assertEqual(self.authorized.read_text(), 'keep this line\n')

    def test_join_failure(self):
        (self.site / 'fail-add').touch()
        self.tick(1)
        self.assertIn('Join the cluster', self.reason)
        self.assertEqual(self.host['state'], 'stopped')
        self.assertNotIn('hidden-', self.reason)

    def test_join_failure_reports_missing_qdevice(self):
        self.members.append(dict(type='node', name='pve3', ip='192.0.2.3'))
        self.cluster.write_text(json.dumps(self.members))
        qdevice = self.site / 'qdevice'
        qdevice.touch()
        (self.site / 'fail-add').touch()
        out = self.tick(1)
        self.assertFalse(qdevice.exists())
        self.assertIn('The QDevice was removed', out)
        self.assertIn('Join the cluster', self.reason)
        self.assertIn('still has an even member count and no QDevice', self.reason)
        self.assertIn('pvecm qdevice setup HOST', self.reason)
        self.assertEqual(self.host['state'], 'stopped')

    def lose_ssh(self, then):
        # The installer loses the connection, and the command goes on without it.
        original = servers.play

        def play(site, step, *args, **kwargs):
            if step == 'add-node':
                then()
                raise RuntimeError('add-node failed: connection lost')
            return original(site, step, *args, **kwargs)
        return patch.object(servers, 'play', play)

    def test_lost_ssh_waits_for_the_join(self):
        def join():
            started = self.site / 'started'
            proc = subprocess.Popen(['flock', self.site / 'proxcloud-join', 'sh', '-c',
                                     'touch "$SITE/started"; sleep 3; pvecm add'], env=os.environ)
            self.addCleanup(proc.wait)
            while not started.exists():
                time.sleep(0.01)

        self.members.append(dict(type='node', name='pve3', ip='192.0.2.3'))
        self.cluster.write_text(json.dumps(self.members))
        (self.site / 'joined').write_text(json.dumps(self.members + [dict(type='node', name='pve2', ip='192.0.2.2')]))
        # The fake pvecm joins only while its temporary access is there.
        with self.lose_ssh(join):
            self.tick(1)
        self.assertEqual(self.host['state'], 'stopped')
        self.assertEqual(self.cluster.read_text(), (self.site / 'joined').read_text())
        self.assertNotIn('qdevice setup', self.reason)

    def test_lost_ssh_with_join_lock_still_held(self):
        book = self.books / '72-servers.yml'
        book.write_text(book.read_text().replace('flock -w 120', 'flock -w 1'))
        with (self.site / 'proxcloud-join').open('a') as lock:
            def join():
                fcntl.flock(lock, fcntl.LOCK_EX)

            with self.lose_ssh(join):
                self.tick(1)
        self.assertEqual(self.host['state'], 'stopped')
        self.assertIn('connection lost', self.reason)

    def test_lost_ssh_and_node_out_of_reach(self):
        def gone():
            self.tool('ssh', 'exit 255')
            entry = yaml.safe_load(self.entry.read_text())
            entry['all']['children']['pve']['hosts']['pve2']['ansible_connection'] = 'ssh'
            self.entry.write_text(yaml.safe_dump(entry))

        # The member still adds the node: no stop, so that the portal does not forget the server.
        self.tool('pgrep', 'test "$2" = "[p]vecm addnode"')
        with self.lose_ssh(gone):
            self.assertIn('UNREACHABLE', self.tick(1))
        self.assertEqual((self.host['state'], self.reason), ('joining', ''))
        # It has ended, and without access the node cannot be added any more.
        self.tool('pgrep', 'exit 1')
        with self.lose_ssh(gone):
            self.tick(1)
        self.assertEqual(self.host['state'], 'stopped')
        self.assertIn('connection lost', self.reason)

    def test_join_refused(self):
        self.fail_at = 'join'
        self.refusal = 'Another member already uses this address.'
        self.assertIn(self.refusal, self.tick(1))
        self.assertEqual(self.calls.read_text().splitlines(), ['hosts', 'join'])

    def test_node_check_failure(self):
        self.tool('chronyc', 'exit 1')
        out = self.tick(1)
        self.assertIn('working chrony (chrony-bad)', self.reason)
        self.assertIn(self.reason, out)
        self.assertNotIn('pvecm', self.calls.read_text())

    def test_test_and_open_failures(self):
        self.refusal = 'The default store is not active.\nhidden-id hidden-secret ' + 'x' * 500
        for self.fail_at, state in [('test', 'testing'), ('open', 'tested')]:
            self.host['state'] = state
            out = self.tick(1)
            self.assertEqual(self.host['state'], 'stopped')
            self.assertNotIn('hidden-', self.reason)
        self.assertIn('The default store is not active.', self.reason)
        self.assertIn(self.reason, out.splitlines())
        self.assertLessEqual(len(self.reason), 500)
        self.assertNotIn('disable', self.calls.read_text())

    def test_guests_the_portal_cannot_see(self):
        rows = [dict(vmid=9200, node='pve2', type='qemu', template=1, pool='pc-templates'), dict(vmid=104, node='pve1', type='qemu')]
        hidden = [dict(vmid=101, node='pve2', type='lxc', pool='pc-templates'), dict(vmid=102, node='pve2', type='qemu', template=0),
                  dict(vmid=103, node='pve2', type='qemu', template=1, pool='proxcloud-system')]
        self.tool('pvesh', 'case "$2" in /cluster/resources) cat "$SITE/guests";; /cluster/status) cat "$SITE/joined";; *) exit 1;; esac')
        # Both are resumed runs: the host is past the join.
        for state in ('testing', 'tested'):
            self.host['state'] = state
            (self.site / 'guests').write_text(json.dumps(rows + hidden))
            self.tick(1)
            self.assertIn('pc-templates: 101, 102, 103.', self.reason)
            self.assertEqual(self.host['state'], 'stopped')
        self.assertNotIn('open', self.calls.read_text().splitlines())
        self.host['state'] = 'tested'
        (self.site / 'guests').write_text(json.dumps(rows))
        self.tick()
        self.assertEqual(self.host['state'], 'open')

    def test_resume_at_each_boundary(self):
        # A hard interruption leaves the portal's state and the two files, not a local step counter.
        steps = ['next', 'prepare', 'add-node', 'cleanup', 'test', 'wait', 'open', 'finish']
        for cut in steps:
            with self.subTest(cut=cut):
                state, calls = 'joining', []

                def play(site, step, server=None, **extra):
                    nonlocal state
                    calls.append(step)
                    if step == 'next':
                        self.pending.write_text(json.dumps(self.host))
                        self.entry.touch()
                        Path(extra['pc_server_status']).write_text(state)
                    state = {'test': 'testing', 'wait': 'tested', 'open': 'open'}.get(step, state)
                    if step == cut and calls.count(cut) == 1:
                        raise KeyboardInterrupt

                with patch.object(servers, 'play', play):
                    with self.assertRaises(KeyboardInterrupt):
                        self.tick()
                    self.tick()
                self.assertEqual((state, calls[-1]), ('open', 'finish'))
                for step in ('test', 'open'):
                    self.assertEqual(calls.count(step), 1)
                self.assertFalse(self.pending.exists() or self.entry.exists())

    def test_interrupted_after_join(self):
        original = servers.play

        def interrupt(*args, **kwargs):
            original(*args, **kwargs)
            if args[1] == 'add-node':
                raise KeyboardInterrupt

        with patch.object(servers, 'play', interrupt), self.assertRaises(KeyboardInterrupt):
            self.tick()
        self.assertEqual(self.authorized.read_text(), 'keep this line\n')
        self.assertEqual(self.host['state'], 'joining')
        # An interrupted template build or portal test can leave a non-template VM for its owner to clean up.
        self.tool('pvesh', '''case "$*" in *cluster/status*) cat "$SITE/cluster";; *qemu*) echo '[{"vmid":100}]';; *) echo '[]';; esac''')
        self.tool('qm', 'echo "100 pc-tmp"')
        self.tick()
        calls = self.calls.read_text().splitlines()
        self.assertEqual(sum(call.startswith('pvecm add') for call in calls), 1)
        self.assertEqual(calls[-4:-1], ['test', 'hosts', 'open'])


if __name__ == '__main__':
    unittest.main()
