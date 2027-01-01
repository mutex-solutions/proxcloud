"""Check the answer bytes and publish a tiny stand-in image twice."""
import hashlib
import os
import re
import subprocess
import sys
import tempfile
import tomllib
import unittest
from pathlib import Path

import yaml

INSTALLER = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(INSTALLER / 'filter_plugins'))
from server_media import media_sha, placeholder


class Media(unittest.TestCase):
    def test_answer(self):
        answer = placeholder(None)
        self.assertNotEqual(answer, placeholder(None))
        self.assertRegex(answer, r'^# proxcloud-answer-v1 [a-f0-9]{32}\n')
        self.assertEqual(len(answer.encode()), 16384)
        config = tomllib.loads(answer)
        self.assertFalse(config['global']['reboot-on-error'])
        self.assertEqual(config['disk-setup']['filter'], {'ID_SERIAL_SHORT': 'proxcloud-placeholder'})
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / 'image'
            for bad in ('no marker', answer * 2, answer.replace('ext4', 'ext3'), answer[:-1]):
                path.write_text(bad)
                with self.assertRaises(ValueError):
                    media_sha(path, answer)
            path.write_text('a' * 4095 + answer + 'z')
            self.assertEqual(media_sha(path, answer), hashlib.sha256(path.read_bytes()).hexdigest())

    def test_publish_once(self):
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            for cmd, script in [('pvecm', ':'), ('pveversion', 'echo pve-manager/9.2.1/release'),
                                ('proxmox-auto-install-assistant', '''echo "$1" >> "$SITE/calls"
                                 if [ "$1" = prepare-iso ]; then cp "$6" "$8"; fi''')]:
                (t / cmd).write_text('#!/bin/sh\n' + script + '\n')
                (t / cmd).chmod(0o755)
            (t / 'group_vars').symlink_to(INSTALLER / 'playbooks/group_vars')
            (t / 'hosts.yml').write_text(yaml.safe_dump({'all': {
                'vars': {'ansible_connection': 'local', 'ansible_become': False, 'ansible_python_interpreter': sys.executable},
                'children': {'mgmt': {'hosts': {'management': {}}}, 'pve': {'hosts': {'pve1': {}}}}}}))
            book = (INSTALLER / 'playbooks/73-server-media.yml').read_text()
            book = re.sub('        - name: (Install the ISO tools|Download the pinned official image).*?(?=        - name:)',
                          '', book, flags=re.S)
            book = book.replace('/var/lib/proxcloud-server-media', str(t / 'media')).replace('/var/tmp', str(t))
            book = book.replace('owner: root, group: root, ', '').replace('            owner: root\n            group: root\n', '')
            (t / 'media.yml').write_text(book)
            env = dict(os.environ, PATH=f"{tmp}:{os.environ['PATH']}", SITE=tmp, ANSIBLE_CONFIG=str(INSTALLER / 'ansible.cfg'))
            for run in range(2):
                done = subprocess.run([str(Path(sys.executable).parent / 'ansible-playbook'), '-i', 'hosts.yml', 'media.yml'],
                                      env=env, cwd=t, capture_output=True, text=True)
                self.assertEqual(done.returncode, 0, done.stdout + done.stderr)
                image, = (t / 'media').glob('*.iso')
                self.assertIn(hashlib.sha256(image.read_bytes()).hexdigest(), done.stdout)
                self.assertEqual((t / 'calls').read_text().splitlines(), ['validate-answer', 'prepare-iso'])
                self.assertFalse(list(t.glob('ansible.*')))
                if run:
                    self.assertIn('changed=0', done.stdout)


if __name__ == '__main__':
    unittest.main()
