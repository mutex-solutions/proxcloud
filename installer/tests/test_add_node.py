"""Exercise the join through the SDN apply without a Proxmox cluster."""
import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import yaml

INSTALLER = Path(__file__).resolve().parents[1]
SERVER = dict(id='host-1', node='pve2', serial='SERIAL', address='192.0.2.2', data_mac='02:00:00:00:00:02',
              root_disk='disk-2', state='installed', closed=False)


class Site(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        t = self.site = Path(tmp.name)
        self.bin = t / 'bin'
        self.bin.mkdir()
        self.calls = t / 'calls'
        self.calls.touch()
        self.host = SERVER.copy()
        self.fail_at = self.reason = ''
        self.authorized = t / 'member/authorized_keys'
        self.authorized.parent.mkdir()
        self.authorized.write_text('keep this line\n')
        self.cluster = t / 'cluster'
        self.members = [dict(type='cluster', name='test', quorate=1), dict(type='node', name='pve1', ip='192.0.2.1')]
        self.cluster.write_text(json.dumps(self.members))
        (t / 'joined').write_text(json.dumps(self.members + [dict(type='node', name='pve2', ip='192.0.2.2')]))
        self.gen = t / 'generated'
        self.gen.mkdir()
        (self.gen / 'admin-api-key.json').write_text(json.dumps({'id': 'hidden-id', 'secretKey': 'hidden-secret'}))
        case = self

        class API(BaseHTTPRequestHandler):
            def reply(self):
                code, data = 200, []
                if self.path.startswith('/admin-api/v1/metal/hosts'):
                    action = self.path.split('/')[-1]
                    if 'hidden-id' not in self.headers.get('Authorization', ''):
                        code = 403
                    elif action == 'hosts':
                        if case.fail_at == 'off':
                            code = 404
                        if case.host and case.host['state'] == 'testing' and case.calls.stat().st_size:
                            case.host['state'] = 'stopped' if case.fail_at == 'test' else 'tested'
                        data = [case.host] if case.host else []
                    elif action == case.fail_at and action in ('join', 'open'):
                        code, data = 409, 'hidden-secret'
                    else:
                        body = self.rfile.read(int(self.headers.get('Content-Length', 0)))
                        if action == 'stop':
                            case.reason = json.loads(body)['reason']
                        elif body:
                            code = 400
                        if action == 'test':
                            code = 202
                        case.host.update(state=dict(join='joining', test='testing', open='open', stop='stopped')[action],
                                         closed=action != 'open')
                        data = case.host
                    with case.calls.open('a') as calls:
                        print(action, file=calls)
                elif self.path == '/api2/json/cluster/sdn':
                    with case.calls.open('a') as calls:
                        print('sdn', file=calls)
                elif self.path == '/api2/json/cluster/status':
                    data = json.loads(case.cluster.read_text())
                elif self.path == '/api2/json/version':
                    data = {'version': '9.2.1'}
                self.send_response(code)
                self.send_header('Content-Type', 'application/json')
                self.end_headers()
                reply = {'data': data}
                if code == 409:
                    reply = {'error': {'code': 'CONFLICT', 'message': case.refusal}, 'details': 'hidden-details'}
                self.wfile.write(json.dumps(reply).encode())

            do_GET = do_PUT = do_POST = reply

            def log_message(self, *_):
                pass

        api = ThreadingHTTPServer(('127.0.0.1', 0), API)
        threading.Thread(target=api.serve_forever, daemon=True).start()
        self.addCleanup(api.server_close)
        self.addCleanup(api.shutdown)
        self.url = f'http://127.0.0.1:{api.server_port}'
        self.env = dict(os.environ, PATH=f"{self.bin}:{os.environ['PATH']}", ANSIBLE_CONFIG=str(t / 'ansible.cfg'),
                        ANSIBLE_LOCAL_TEMP=str(t / 'local'), ANSIBLE_REMOTE_TEMP=str(t / 'remote'), SITE=str(t))
        hosts = {'all': {'vars': {'ansible_connection': 'local', 'ansible_python_interpreter': sys.executable,
                                  'ansible_become': False, 'proxcloud': {'mgmt': {'ssh_public_key': 'public'}}},
                         'hosts': {'localhost': {'pc_api': self.url + '/api2/json',
                                                 'pc_vault': {'pve_token_id': 'id', 'pve_token_secret': 'secret'}}},
                         'children': {'pve': {'hosts': {'pve1': {}}}, 'mgmt': {'hosts': {'mgmt1': {}}}}}}
        (t / 'hosts.yml').write_text(yaml.safe_dump(hosts))
        shutil.copy(INSTALLER / 'ansible.cfg', t)
        for folder in ('action_plugins', 'filter_plugins', 'library'):
            (t / folder).symlink_to(INSTALLER / folder)
        self.books = t / 'playbooks'
        self.books.mkdir()
        (t / 'host_vars').mkdir()
        (t / 'host_vars/localhost.yml').write_text(yaml.safe_dump({'pc_repo_root': str(INSTALLER.parent)}))
        for folder in ('group_vars', 'tasks'):
            (self.books / folder).symlink_to(INSTALLER / 'playbooks' / folder)
        add = (INSTALLER / 'playbooks/70-add-node.yml').read_text().split('    - name: Wait for SDN')[0]
        (self.books / '70-add-node.yml').write_text(add.replace('/etc/pve', str(t)).replace('/run/lock', str(t)))
        self.tool('pveversion', 'echo pve-manager/9.2.1/release')
        for name in ('qm', 'pct', 'chronyc', 'zpool'):
            self.tool(name, ':')
        self.tool('ping', 'echo "min/avg/max = 0.1/0.2/0.3/0.1 ms"')
        self.tool('pvecm', '''echo pvecm "$@" >> "$SITE/calls"
            if [ "$1" = add ]; then
              if [ -d "$SITE/node" ]; then
                grep -q '^ssh-ed25519 TESTKEY proxcloud-join-pve2$' "$SITE/member/authorized_keys"
                grep -q '^192.0.2.1 ssh-ed25519 MEMBER$' "$SITE/node/known_hosts"
              fi
              test ! -e "$SITE/fail-add" || exit 1
              cp "$SITE/joined" "$SITE/cluster"
              echo joined > "$SITE/corosync.conf"
            elif [ "$1" = qdevice ]; then
              test "$2" = remove
              rm "$SITE/qdevice"
            else
              echo 'Quorate: Yes'
              if [ -e "$SITE/qdevice" ]; then echo 'Flags: Quorate Qdevice'; fi
            fi''')
        self.tool('ha-manager', 'echo ha "$@" >> "$SITE/calls"')
        self.tool('pvesh', '''case "$*" in
            set*) echo pvesh "$@" >> "$SITE/calls";;
            'get /cluster/status'*) cat "$SITE/cluster";;
            *) echo '[]';; esac''')

    def tool(self, name, script):
        path = self.bin / name
        path.write_text('#!/bin/sh\nset -e\n' + script + '\n')
        path.chmod(0o755)


class AddNode(Site):
    def test_closed_and_manual(self):
        t = self.site
        (t / 'new.yml').write_text('pve: {hosts: {pve2: {ansible_host: 192.0.2.2}}}\n')
        for closed in (False, True):
            self.cluster.write_text(json.dumps(self.members))
            self.calls.write_text('')
            args = [str(Path(sys.executable).parent / 'ansible-playbook'), '-i', 'hosts.yml', '-i', 'new.yml',
                    'playbooks/70-add-node.yml', '-e', 'pc_node=pve2', '-e', 'pc_site_dir=' + str(t)]
            if closed:
                args += ['-e', 'pc_node_closed=true']
            proc = subprocess.run(args, env=self.env, cwd=t, capture_output=True, text=True)
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            expected = ['pvecm add 192.0.2.1 --use_ssh --link0 192.0.2.2']
            if closed:
                expected += ['pvecm status', 'pvesh set /nodes/pve2/firewall/options --nftables 1',
                             'ha crm-command node-maintenance enable pve2']
            self.assertEqual(self.calls.read_text().splitlines(), expected + ['sdn'])

    def test_closed_node_gets_its_own_templates(self):
        play = yaml.safe_load((INSTALLER / 'playbooks/20-templates.yml').read_text())[0]
        task = next(t for t in play['tasks'] if t.get('name') == 'Decide the nodes')
        show = {'ansible.builtin.copy': {'dest': str(self.site / 'nodes'), 'content': '{{ pc_template_nodes | to_json }}'}}
        (self.books / 'nodes.yml').write_text(yaml.safe_dump([{'hosts': 'localhost', 'gather_facts': False, 'tasks': [task, show]}]))
        for closed, shared, want in ((False, True, ['pve1']), (True, True, ['pve1', 'pve2']), (True, False, ['pve1', 'pve2'])):
            extra = dict(pc_node='pve2', pc_node_closed=closed, pc_nodes=['pve2', 'pve1'], pc_default_shared=shared,
                         pc={'templates': {'per_node': 'auto'}}, pc_site_dir=str(self.site))
            proc = subprocess.run([str(Path(sys.executable).parent / 'ansible-playbook'), '-i', 'hosts.yml', 'playbooks/nodes.yml',
                                   '-e', json.dumps(extra)], env=self.env, cwd=self.site, capture_output=True, text=True)
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            self.assertEqual(json.loads((self.site / 'nodes').read_text()), want)


if __name__ == '__main__':
    unittest.main()
