"""Unprivileged checks; smoke.py drives the same commands over a real guest agent."""
import contextlib
import hashlib
import io
import json
from pathlib import Path
import runpy
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch
import xml.etree.ElementTree as ET

import yaml

HERE = Path(__file__).resolve().parent
TOOL = HERE / 'pc-migrate'
m = runpy.run_path(str(TOOL))


def sample(name):
    return json.loads((HERE / 'samples' / (name + '.json')).read_text())


NETWORK = sample('repair.in')['network']
NETPLAN = '/etc/netplan/50-cloud-init.yaml'
FILES = {
    NETPLAN: b'network: {version: 2, ethernets: {ens33: {addresses: [192.0.2.12/24]}}}',
    '/etc/NetworkManager/system-connections/Wired connection 1.nmconnection':
        b'[connection]\ninterface-name=ens33\n[ipv4]\nmethod=manual\naddress1=192.0.2.12/24,192.0.2.1\n',
    '/etc/sysconfig/network-scripts/ifcfg-ens33': b'DEVICE="ens33"\nIPADDR=192.0.2.12\nPREFIX=24\n',
    '/etc/network/interfaces': b'auto lo\niface lo inet loopback\nauto ens33\niface ens33 inet static\n address 192.0.2.12/24\n',
}


class Disk:
    def __init__(self, files):
        self.files = dict(files)
        self.links = set()
        self.modes = {}

    def is_symlink(self, path):
        return path in self.links

    def exists(self, path):
        return path in self.files or self.is_dir(path)

    def is_dir(self, path, **kw):
        return any(f.startswith(path + '/') for f in self.files)

    def is_file(self, path, **kw):
        return path in self.files

    def ls(self, path):
        return sorted(f[len(path) + 1:] for f in self.files if str(Path(f).parent) == path)

    def filesize(self, path):
        return len(self.files[path])

    def read_file(self, path):
        return self.files[path]

    def lstatns(self, path):
        return {'st_nlink': 1}

    def mkdir_p(self, path):
        pass

    def write(self, path, data):
        self.files[path] = data

    def chmod(self, mode, path):
        self.modes[path] = mode


class Migration(unittest.TestCase):
    def test_smoke_reports_agent_eof(self):
        rpc = runpy.run_path(str(HERE / 'smoke.py'))['rpc']
        with self.assertRaisesRegex(ConnectionError, 'guest-exec-status'):
            rpc(io.BytesIO(), 'guest-exec-status', pid=1)

    def test_smoke_reports_qemu_failure(self):
        check = runpy.run_path(str(HERE / 'smoke.py'))['check']
        popen = subprocess.Popen

        def fail(args, **kwargs):
            self.assertEqual(args[args.index('-qmp') + 1], 'stdio')
            console = args[args.index('-serial') + 1].removeprefix('file:')
            Path(console).write_text('guest console')
            return popen([sys.executable, '-I', '-c', '''
import json, sys
assert json.loads(sys.stdin.readline()) == {"execute": "qmp_capabilities"}
print('{"event":"SHUTDOWN","data":{"reason":"guest-reset"}}')
sys.exit("firmware error")
'''], **kwargs)

        with patch.dict(check.__globals__, fixture=lambda *_: []), patch.object(subprocess, 'Popen', fail), \
                contextlib.redirect_stderr(io.StringIO()) as err, self.assertRaises(FileNotFoundError):
            check('test.iso', None, None)
        for message in ('QEMU exit code 1', 'firmware error', 'guest console', 'guest-reset', 'runner oom_kill'):
            self.assertIn(message, err.getvalue())

    def test_samples_and_limit(self):
        for op in ('inspect', 'repair'):
            req = sample(op + '.in')
            self.assertEqual(m['request']([op, json.dumps(req)]), req)
        bad = ['{}', '{"version":1,"version":1,"disks":2}', ' ' * 4096 + json.dumps(sample('inspect.in'))]
        for change in ({'os': 'linux'}, {'disks': True}, {'disks': 0}, {'disks': 17}, {'version': 1.0}):
            bad.append(json.dumps(sample('inspect.in') | change))
        for text in bad:
            proc = subprocess.run([sys.executable, '-I', TOOL, 'inspect', text], capture_output=True)
            self.assertEqual((proc.returncode, json.loads(proc.stdout), proc.stderr), (2, {'version': 1, 'error': 'request'}, b''))
        for change in ({'prefix': True}, {'prefix': 31}, {'mac': 'ff:ff:ff:ff:ff:ff'}, {'mac': '02:00:00:00:00:01;'},
                       {'gateway': '198.51.100.1'}, {'address': '192.0.2.255'}, {'dns': [';']}, {'dns': [1]}, {'cmd': 'x'}):
            req = sample('repair.in') | {'network': NETWORK | change}
            with self.assertRaises(m['Failure']):
                m['request'](['repair', json.dumps(req)])

    def test_repair_refuses_before_conversion(self):
        req = sample('repair.in')
        for change, reason in (({'clean': False}, 'dirty'), ({'bootDisk': 1}, 'boot'), ({'bootDisk': None}, 'boot'),
                               ({'os': 'windows'}, 'unsupported'), ({'nics': []}, 'network')):
            with self.assertRaisesRegex(m['Failure'], reason):
                m['preflight'](req, sample('inspect.out') | change)

    def test_network(self):
        for path, content in FILES.items():
            with self.subTest(path=path):
                disk = Disk({path: content, '/etc/hostname': b'$(false)\n'})
                profiles = m['profiles'](disk)
                self.assertEqual(m['nics'](profiles), sample('inspect.out')['nics'])
                if not shutil.which('cloud-init'):
                    self.skipTest('needs cloud-init')
                m['configure'](disk, profiles[0], NETWORK, True)
                self.assertEqual(disk.files['/etc/cloud/cloud-init.disabled'], b'')
                self.assertIn(b'NAME="ens33"', disk.files[m['RULE']])
                self.assertIn(NETWORK['mac'].encode(), disk.files[m['RULE']])
                self.assertEqual(disk.modes[path], 0o600)
                for address in ('192.0.2.20', '192.0.2.1', '192.0.2.53'):
                    self.assertIn(address.encode(), disk.files[path])
                self.assertNotIn(b'192.0.2.12', disk.files[path])
                profile = m['profiles'](disk)[0]
                self.assertTrue(m['matches'](profile, NETWORK))
                for key, value in (('prefix', 25), ('gateway', '192.0.2.2'), ('dns', [])):
                    self.assertFalse(m['matches'](profile, NETWORK | {key: value}))
                with patch.dict(m['configure'].__globals__, render=None):
                    m['configure'](disk, profile, NETWORK, False)

    def test_dhcp_or_changed_binding_always_rewritten(self):
        for contents in (b'network: {ethernets: {ens33: {dhcp4: true}}}',
                         b'network: {ethernets: {ens33: {addresses: [192.0.2.20/24], gateway4: 192.0.2.1, nameservers: {addresses: [192.0.2.53]}, match: {macaddress: "02:00:00:00:00:03"}}}}'):
            self.assertFalse(m['matches'](m['profiles'](Disk({NETPLAN: contents}))[0], NETWORK))

    def test_netplan_rebinds_hardware_and_keeps_renderers(self):
        fixed = {'addresses': ['192.0.2.20/24'], 'gateway4': '192.0.2.1', 'nameservers': {'addresses': ['192.0.2.53']}}
        for row, global_renderer, local_renderer in (
                (fixed | {'match': {'driver': 'vmxnet3'}}, 'NetworkManager', 'networkd'),
                (fixed | {'match': {'name': 'en*', 'macaddress': NETWORK['mac']}}, None, 'NetworkManager'),
                (fixed | {'match': {'macaddress': '02:00:00:00:00:03'}}, 'networkd', None),
                ({'dhcp4': True}, 'NetworkManager', None),
                ({'routes': [{'to': 'default', 'via': '192.0.2.2'}]}, 'networkd', None),
                ({'dhcp4': True}, None, 'NetworkManager')):
            with self.subTest(row=row, global_renderer=global_renderer, local_renderer=local_renderer):
                network = {'version': 2, 'ethernets': {'ens33': row}}
                if global_renderer:
                    network['renderer'] = global_renderer
                if local_renderer:
                    row['renderer'] = local_renderer
                disk = Disk({NETPLAN: yaml.safe_dump({'network': network}).encode()})
                profile, = m['profiles'](disk)
                self.assertFalse(m['matches'](profile, NETWORK))
                m['configure'](disk, profile, NETWORK, False)
                result = yaml.safe_load(disk.files[NETPLAN])['network']
                nic = result['ethernets']['ens33']
                self.assertEqual(nic['match'], {'macaddress': NETWORK['mac']})
                self.assertEqual(result.get('renderer'), global_renderer)
                self.assertEqual(nic.get('renderer'), local_renderer)
                self.assertTrue(m['matches'](m['profiles'](disk)[0], NETWORK))
        disk = Disk({NETPLAN: b'network: {renderer: invalid, ethernets: {ens33: {dhcp4: true}}}'})
        with self.assertRaisesRegex(m['Failure'], 'network'):
            m['configure'](disk, m['profiles'](disk)[0], NETWORK, False)
        self.assertNotIn(NETPLAN, disk.modes)

    def test_netplan_rebind_keeps_the_existing_profile(self):
        nic = {'set-name': 'ens33', 'match': {'driver': 'vmxnet3'}, 'mtu': 1400, 'renderer': 'networkd',
               'addresses': ['192.0.2.20/24'], 'nameservers': {'addresses': ['192.0.2.53']},
               'routes': [{'to': 'default', 'via': '192.0.2.1'},
                          {'to': '198.51.100.0/24', 'via': '192.0.2.2', 'metric': 20}]}
        config = {'network': {'version': 2, 'renderer': 'NetworkManager', 'ethernets': {'uplink': nic}}}
        disk = Disk({NETPLAN: yaml.safe_dump(config).encode()})
        m['configure'](disk, m['profiles'](disk)[0], NETWORK, False)
        nic['match'] = {'macaddress': NETWORK['mac']}
        self.assertEqual(yaml.safe_load(disk.files[NETPLAN]), config)

        # A new subnet may invalidate old routes. Never silently drop them.
        moved = NETWORK | {'address': '203.0.113.20', 'gateway': '203.0.113.1'}
        for routes in (nic['routes'], [{'to': '198.51.100.0/24', 'via': '192.0.2.2'}],
                       [{'to': 'default', 'via': '192.0.2.1', 'table': 10}], [{'to': 'default', 'via': '2001:db8::1'}]):
            with self.subTest(routes=routes):
                nic['routes'] = routes
                disk = Disk({NETPLAN: yaml.safe_dump(config).encode()})
                with self.assertRaisesRegex(m['Failure'], 'network'):
                    m['configure'](disk, m['profiles'](disk)[0], moved, False)
                self.assertFalse(disk.modes)

    def test_netplan_never_drops_ipv6(self):
        fixed = {'match': {'driver': 'vmxnet3'}, 'nameservers': {'addresses': ['192.0.2.53']}, 'addresses': ['192.0.2.20/24', '2001:db8::20/64']}
        moved = NETWORK | {'address': '203.0.113.20', 'gateway': '203.0.113.1'}
        for ways in ({'gateway4': '192.0.2.1', 'gateway6': '2001:db8::1'},
                     {'routes': [{'to': 'default', 'via': '192.0.2.1'}, {'to': 'default', 'via': '2001:db8::1'}]}):
            with self.subTest(ways=ways):
                config = {'network': {'version': 2, 'ethernets': {'ens33': fixed | ways}}}
                contents = yaml.safe_dump(config).encode()
                disk = Disk({NETPLAN: contents})
                with self.assertRaisesRegex(m['Failure'], 'network'):
                    m['configure'](disk, m['profiles'](disk)[0], moved, False)
                self.assertFalse(disk.modes)
                # The same address on the new card: only the binding changes.
                m['configure'](disk, m['profiles'](disk)[0], NETWORK, False)
                config['network']['ethernets']['ens33']['match'] = {'macaddress': NETWORK['mac']}
                self.assertEqual(yaml.safe_load(disk.files[NETPLAN]), config)

    def test_no_links_hardlinks_or_untrusted_names(self):
        for link in ('/etc', '/etc/netplan', NETPLAN, '/etc/udev', m['RULE'], '/etc/cloud/cloud-init.disabled'):
            disk = Disk({NETPLAN: FILES[NETPLAN]})
            disk.links.add(link)
            with self.assertRaisesRegex(m['Failure'], 'unsafe'):
                m['configure'](disk, m['profiles'](disk)[0], NETWORK, True)
        disk = Disk({NETPLAN: FILES[NETPLAN]})
        disk.lstatns = lambda _: {'st_nlink': 2}
        with self.assertRaisesRegex(m['Failure'], 'unsafe'):
            m['write'](disk, NETPLAN, b'x')
        for bad in ('../x', '$(false)', 'x;false', 'x"', 'x\n', 'x' * 65):
            for files in ({NETPLAN: FILES[NETPLAN].replace(b'ens33', bad.encode())},
                          {'/etc/netplan/' + bad + '.yaml': FILES[NETPLAN]}):
                if '/' in bad and NETPLAN not in files:
                    continue  # a slash cannot occur in a directory entry
                with self.assertRaises(m['Failure']):
                    m['profiles'](Disk(files))
        with self.assertRaises(m['Failure']):
            m['profiles'](Disk({NETPLAN: b'x' * 65537}))

    def test_mount_resolves_only_the_inspected_root(self):
        root = '/dev/sda2'
        uuid = '12345678-1234-1234-1234-123456789abc'
        spec = '/dev/disk/by-uuid/' + uuid
        g = Mock()
        g.inspect_os.return_value = [root]
        g.inspect_get_type.return_value = 'linux'
        for writable, mode in ((False, 'ro'), (True, 'rw')):
            g.reset_mock()
            g.inspect_get_mountpoints.return_value = {'/': spec}
            g.findfs_uuid.return_value = root
            self.assertEqual(m['mount'](g, writable), (root, 'linux'))
            g.findfs_uuid.assert_called_once_with(uuid)
            g.mount_options.assert_called_once_with(mode + ',nodev,nosuid,noexec', root, '/')
        for source, result in ((spec, '/dev/sdb2'), (spec, RuntimeError()), (spec + '/', None),
                               (spec.replace('by-uuid', 'by-partuuid'), None), ('/dev/sdb2', None)):
            with self.subTest(source=source, result=result):
                g.reset_mock()
                g.inspect_get_mountpoints.return_value = {'/': source}
                g.findfs_uuid.side_effect = [result]
                with self.assertRaisesRegex(m['Failure'], 'unsupported'):
                    m['mount'](g, True)
                self.assertEqual(g.findfs_uuid.call_count, int(source == spec))
                g.mount_options.assert_not_called()

    def test_sample_outputs_and_first_boot(self):
        disk = Disk({NETPLAN: FILES[NETPLAN], '/etc/cloud/cloud.cfg': b''})
        disk.list_filesystems = lambda: {'/dev/sda1': 'ext4', '/dev/sdb1': 'ext4'}
        disk.tune2fs_l = lambda dev: {'Filesystem state': 'clean', 'Filesystem features': 'has_journal'}
        disk.umount_all = lambda: None
        mock = dict(guest=lambda *a, **kw: contextlib.nullcontext(disk), mount=lambda *a, **kw: ('/dev/sda1', 'linux'),
                    run=Mock(), boot=lambda *a: (0, None), check_linux=Mock())
        disks = ['/dev/vda', '/dev/vdb']
        with patch.dict(m['inspect'].__globals__, mock):
            facts = m['inspect'](disks, False)
            self.assertEqual(facts, sample('inspect.out'))
            disk.files['/usr/sbin/qemu-ga'] = b'x'
            self.assertTrue(m['inspect'](disks, False)['agentInstalled'])
            del disk.files['/usr/sbin/qemu-ga']
            req = sample('repair.in')
            disk.files['/usr/lib/virt-sysprep/scripts/5000-0003-install-qga'] = b'install'
            disk.files[NETPLAN] = (b'network: {ethernets: {ens33: {addresses: [192.0.2.20/24], '
                                     b'gateway4: 192.0.2.1, nameservers: {addresses: [192.0.2.53]}}}}')
            self.assertEqual(m['repair'](req, disks, facts, False), sample('repair.out'))
            mock['check_linux'].assert_called_once()
            self.assertEqual(mock['run'].call_args.args[0][0], 'virt-v2v-in-place')
            with patch.dict(m['repair'].__globals__, boot=lambda *_: (0, (2, '/EFI/debian/grubx64.efi'))):
                self.assertEqual(m['repair'](req, disks, facts, True), sample('repair.out'))
                self.assertEqual(mock['run'].call_args.args[0], [
                    'efibootmgr', '--create', '--disk', '/dev/vda', '--part', '2',
                    '--label', 'Migrated OS', '--loader', r'\EFI\debian\grubx64.efi'])
            for field, result, code in (('mount', ('/dev/sda1', 'windows'), 'verify-os'), ('boot', (None, None), 'verify-boot')):
                with patch.dict(m['repair'].__globals__, {field: Mock(return_value=result)}), self.assertRaisesRegex(m['Failure'], code):
                    m['repair'](req, disks, facts, False)
            mock['run'].side_effect = subprocess.CalledProcessError(1, ['converter'])
            with self.assertRaisesRegex(m['Failure'], 'convert'):
                m['repair'](req, disks, facts, False)

    def test_verification_errors(self):
        disk = Disk({'/boot/initrd.img-1': b'x'})
        with self.assertRaisesRegex(m['Failure'], 'verify-grub'):
            m['initrd'](disk)
        disk.files['/boot/grub/grub.cfg'] = b'set default="0"\nmenuentry linux {\n initrd /initrd.img-1\n}\n'
        disk.download = Mock()
        with patch.dict(m['check_linux'].__globals__, run=Mock(side_effect=subprocess.CalledProcessError(1, ['lsinitramfs']))), \
                self.assertRaisesRegex(m['Failure'], 'verify-list'):
            m['check_linux'](disk, Path('/tmp'))
        disk.read_file = Mock(return_value=b'wrong')
        with self.assertRaisesRegex(m['Failure'], 'verify-write'):
            m['write'](disk, NETPLAN, b'new')

    def test_no_unbounded_or_internal_error_output(self):
        for failure, code, error in ((m['Failure']('boot'), 3, {'version': 1, 'error': 'boot'}),
                                     (m['Failure']('verify-blk'), 4, sample('error')),
                                     (RuntimeError('private details'), 4, {'version': 1, 'error': 'inspect'}),
                                     (None, 3, {'version': 1, 'error': 'unsafe'})):
            fake = Mock(side_effect=failure, return_value={'tooBig': 'x' * 65536})
            with patch.dict(m['main'].__globals__, execute=fake), contextlib.redirect_stdout(io.StringIO()) as out:
                self.assertEqual(m['main'](['inspect']), code)
            self.assertEqual(json.loads(out.getvalue()), error)

    def test_windows_interface_name_and_dhcp(self):
        g = Mock()
        g.hivex_node_get_child.side_effect = lambda _, key: key
        g.hivex_node_children.return_value = [{'hivex_node_h': 7}]
        g.hivex_node_name.return_value = '{00000000-0000-0000-0000-000000000001}'
        g.inspect_get_windows_current_control_set.return_value = 'ControlSet001'
        g.hivex_node_get_value.side_effect = lambda _, key: key
        values = {'Name': 'Ethernet'.encode('utf-16le'), 'IPAddress': '192.0.2.12'.encode('utf-16le'), 'EnableDHCP': bytes(4)}
        g.hivex_value_value.side_effect = values.get
        with patch.dict(m['windows'].__globals__, registry=lambda *_: contextlib.nullcontext('services')):
            self.assertEqual(m['windows'](g, 'root'), (True, [{'name': 'Ethernet', 'addresses': ['192.0.2.12']}]))
            values['EnableDHCP'] = (1).to_bytes(4, 'little')
            self.assertEqual(m['windows'](g, 'root'), (True, [{'name': 'Ethernet', 'addresses': []}]))

    def test_windows_needs_both_boot_drivers(self):
        g = Mock()
        g.hivex_node_get_child.side_effect = lambda _, key: 0 if key == 'StartOverride' else key
        g.hivex_node_get_value.side_effect = lambda node, key: node
        with patch.dict(m['check_windows'].__globals__, registry=lambda *_: contextlib.nullcontext('services')):
            for disabled in ('netkvm', 'viostor'):
                g.hivex_value_value.side_effect = lambda key: (3 if key == disabled else 0).to_bytes(4, 'little')
                with self.assertRaisesRegex(m['Failure'], 'verify'):
                    m['check_windows'](g, 'root')
            g.hivex_value_value.side_effect = lambda _: bytes(4)
            m['check_windows'](g, 'root')

    def test_efi_loader_and_ambiguous_boot(self):
        g = Disk({'/EFI/ubuntu/shimx64.efi': b'MZ'})
        g.list_devices = lambda: ['/dev/sda', '/dev/sdb']
        g.list_partitions = lambda: ['/dev/sdb2']
        g.part_to_dev = lambda part: part[:-1]
        g.part_to_partnum = lambda part: int(part[-1])
        g.part_get_parttype = lambda _: 'gpt'
        g.part_get_gpt_type = lambda *_: m['ESP']
        g.vfs_type = lambda _: 'vfat'
        g.mount_ro = lambda *_: None
        g.umount_all = lambda: None
        g.pread = lambda path, count, offset: g.files[path][offset:offset+count]
        self.assertEqual(m['boot'](g, 'linux', True), (1, (2, '/EFI/ubuntu/shimx64.efi')))
        g.list_partitions = lambda: ['/dev/sda1', '/dev/sdb2']
        self.assertEqual(m['boot'](g, 'linux', True), (None, None))

    def test_conversion_order_and_windows_mac(self):
        with tempfile.TemporaryDirectory() as tmp:
            req = sample('repair.in') | {'os': 'windows'}
            xml = Path(tmp) / 'guest.xml'
            args = m['conversion'](req, ['/dev/vda', '/dev/vdb'], xml, True)
            self.assertEqual(args[args.index('--mac') + 1], '02:00:00:00:00:01:ip:192.0.2.20,192.0.2.1,24,192.0.2.53')
            self.assertEqual(args[args.index('--block-driver') + 1], 'virtio-blk')
            disks = ET.parse(xml).findall('devices/disk')
            self.assertEqual([d.find('source').get('dev') for d in disks], ['/dev/vda', '/dev/vdb'])
            self.assertTrue(all(d.get('type') == 'block' and d.find('driver').get('type') == 'raw' for d in disks))
            self.assertNotIn('--mac', m['conversion'](sample('repair.in'), ['/dev/vda', '/dev/vdb'], xml, False))

    def test_driver_media_verified_before_mount(self):
        digest = hashlib.sha256(b'good').hexdigest()
        for data in (b'evil', b'goo', b'good!', b'good'):
            self.assertEqual(m['verified'](io.BytesIO(data), 4, digest), data == b'good')

    def test_initrd_and_default(self):
        good = b'lib/modules/1/virtio_blk.ko.xz\nlib/modules/1/virtio_net.ko.zst\n'
        self.assertEqual(m['modules'](good), {b'blk', b'net'})
        self.assertEqual(m['modules'](good.replace(b'_net.', b'_net_extra.')), {b'blk'})
        disk = Disk({'/boot/initrd.img-1': b'x', '/boot/initrd.img-2': b'y',
                     '/boot/grub/grub.cfg': b'set default="0"\nmenuentry first {\n initrd /boot/initrd.img-2\n}\n'})
        self.assertEqual(m['initrd'](disk)[0], '/boot/initrd.img-2')
        disk.files['/boot/grub/grub.cfg'] = b'set default="saved"\n'
        with self.assertRaises(m['Failure']):
            m['initrd'](disk)

    def test_noble_builtin_virtio(self):
        # Ubuntu 24.04 cloud, with /boot on its own filesystem. Only the default counts.
        grub = b'''   set default="${next_entry}"
   set default="0"
menuentry 'Ubuntu' {
    linux /vmlinuz-6.8.0-155-generic root=LABEL=cloudimg-rootfs ro  console=tty1 console=ttyS0
    initrd /initrd.img-6.8.0-155-generic
}
submenu 'Advanced options for Ubuntu' {
    menuentry 'Old' {
        linux /vmlinuz-old
        initrd /initrd.img-old
    }
}
'''
        image = '/boot/initrd.img-6.8.0-155-generic'
        kernel = '/boot/vmlinuz-6.8.0-155-generic'
        cfg = '/boot/config-6.8.0-155-generic'
        config = b'CONFIG_VIRTIO_PCI=y\nCONFIG_VIRTIO_BLK=y\nCONFIG_VIRTIO_NET=y\n'
        files = {'/boot/grub/grub.cfg': grub, image: b'initrd', kernel: b'kernel', cfg: config,
                 '/boot/config-old': config, '/boot/initrd.img-old': b'old', image + '.pre-v2v': b'old'}

        def check(changes, listing=b'init\nusr/lib/modules/virtio-rng.ko.zst\n', boot='/boot'):
            disk = Disk(files | changes)
            disk.mountpoints = lambda: {'/dev/sda16': boot}
            disk.download = Mock()
            with patch.dict(m['check_linux'].__globals__, run=lambda args, stdout: stdout.write(listing)):
                m['check_linux'](disk, Path('/tmp'))
            disk.download.assert_called_once_with(image, '/tmp/initrd')

        check({})
        modular = config.replace(b'NET=y', b'NET=m')
        mixed = b'init\nusr/lib/modules/6.8.0-155-generic/kernel/drivers/net/virtio_net.ko.zst\n'
        check({cfg: modular}, mixed)
        with self.assertRaisesRegex(m['Failure'], 'verify-net'):
            check({cfg: modular}, mixed.replace(b'6.8.0-155-generic', b'old'))
        with self.assertRaisesRegex(m['Failure'], 'verify-initrd'):
            check({}, b'')
        for changes, code in (({cfg: modular}, 'verify-net'), ({cfg: config.replace(b'BLK=y', b'BLK=m')}, 'verify-blk'),
                              ({cfg: config.replace(b'PCI=y', b'PCI=m')}, 'verify-pci'),
                              ({cfg: b''}, 'verify-blk'), ({kernel: b''}, 'verify-kernel'),
                              ({'/boot/grub/grub.cfg': grub.replace(b'vmlinuz-6.8.0-155-generic', b'vmlinuz-old')}, 'verify-kernel'),
                              ({image: b''}, 'verify-initrd'), ({'/boot/grub/grubenv': b'next_entry=1\n'}, 'verify-default'),
                              ({'/boot/grub/grub.cfg': grub.replace(b'"0"', b'"1"')}, 'verify-menu')):
            with self.subTest(code=code), self.assertRaisesRegex(m['Failure'], '^' + code + '$'):
                check(changes)
        with self.assertRaisesRegex(m['Failure'], 'verify-kernel'):
            check({}, boot='/')
        with self.assertRaisesRegex(m['Failure'], 'unsafe'):
            check({cfg: b'x' * ((1 << 20) + 1)})

    def test_grub_default_with_one_initramfs(self):
        cfg = '/boot/grub/grub.cfg'
        default = b'set default="1"\n'
        linux = b'menuentry linux {\n initrd /boot/initrd.img-1\n}\n'
        other = b'menuentry other {\n chainloader +1\n}\n'
        disk = Disk({'/boot/initrd.img-1': b'x', cfg: default + other + linux})
        with self.subTest(body=disk.files[cfg]):
            self.assertEqual(m['initrd'](disk)[0], '/boot/initrd.img-1')
        for body in (default + linux + other, default + linux, default, default + other + linux.rstrip(b'}\n'),
                     default + linux + other + b'function fallback {\n initrd /initrd.img-1\n}\n',
                     b'set default="${saved_entry}"\n' + linux,
                     default + other + b'submenu advanced {\n' + linux + b'}\n'):
            with self.subTest(body=body), self.assertRaisesRegex(m['Failure'], 'verify'):
                disk.files[cfg] = body
                m['initrd'](disk)
        del disk.files[cfg]
        with self.assertRaisesRegex(m['Failure'], 'verify'):
            m['initrd'](disk)

    def test_grub_pending_boot_override(self):
        disk = Disk({'/boot/initrd.img-1': b'x', '/boot/grub/grub.cfg':
                     b'set default="${next_entry}"\nset default="0"\nmenuentry linux {\n initrd /initrd.img-1\n}\n'})
        self.assertEqual(m['initrd'](disk)[0], '/boot/initrd.img-1')
        disk.files['/boot/grub/grubenv'] = b'next_entry=1\n'
        with self.assertRaisesRegex(m['Failure'], 'verify'):
            m['initrd'](disk)

    def test_saved_boot_loader_entry(self):
        # A second installed kernel must not make us check the wrong initramfs.
        disk = Disk({'/boot/initramfs-1.img': b'old', '/boot/initramfs-2.img': b'new',
                     '/boot/grub2/grub.cfg': b'set default="${saved_entry}"\nblscfg\n',
                     '/boot/grub2/grubenv': b'# GRUB Environment Block\nsaved_entry=system-2\n',
                     '/boot/loader/entries/system-2.conf': b'linux /vmlinuz-2\ninitrd /initramfs-2.img\n'})
        self.assertEqual(m['initrd'](disk)[0], '/boot/initramfs-2.img')
        for value in (b'../other', b'absent', b'$(false)'):
            disk.files['/boot/grub2/grubenv'] = b'saved_entry=' + value + b'\n'
            with self.assertRaises(m['Failure']):
                m['initrd'](disk)

    def test_unexpected_disk_or_nic_never_opens_guest(self):
        probe = Mock()
        args = ['inspect', json.dumps(sample('inspect.in'))]
        for disks, nics, reason in ((['vda'], [], 'disks'), (['vda', 'vdc'], [], 'disks'),
                                    (['vda', 'vdb', 'sda'], [], 'disks'), (['vda', 'vdb'], ['ens33'], 'unsafe')):
            with patch.object(Path, 'iterdir', side_effect=[map(Path, disks), map(Path, nics)]), \
                    patch.object(m['os'], 'lstat', return_value=Mock(st_mode=m['stat'].S_IFBLK)), \
                    patch.dict(m['execute'].__globals__, inspect=probe), self.assertRaisesRegex(m['Failure'], reason):
                m['execute'](args)
        probe.assert_not_called()

    def test_boot_order_and_dirty_filesystems(self):
        class Guest:
            def pread_device(self, dev, count, off):
                return ((b'GRUB' if dev == '/dev/sdb' else b'').ljust(510, b'\0') + b'\x55\xaa')[off:off+count]

            def list_devices(self):
                return ['/dev/sda', '/dev/sdb']

            def list_partitions(self):
                return []

            def tune2fs_l(self, dev):
                return {'Filesystem state': 'clean', 'Filesystem features': 'has_journal needs_recovery'}

        g = Guest()
        self.assertEqual(m['boot'](g, 'linux', False)[0], 1)
        self.assertFalse(m['clean'](g, '/dev/sda1', 'ext4'))
        self.assertFalse(m['clean'](g, '/dev/sda1', 'unknown'))


if __name__ == '__main__':
    unittest.main()
