"""Hosted ISO test. No network, loop device, host mount or guest login."""
import base64
import json
import os
from pathlib import Path
import re
import select
import shutil
import socket
import subprocess
import sys
import tempfile
import time

HERE = Path(__file__).resolve().parent
MIB = 1 << 20

# Chosen once: a KVM that goes away between two cases has to fail, not to turn the next case into hours of emulation.
ACCEL, CPU = ('kvm', 'host') if os.access('/dev/kvm', os.W_OK) else ('tcg', 'qemu64')


def run(*args, **options):
    subprocess.run(args, check=True, **options)


def fixture(folder, profile, efi=False, image=None):
    """Two independent raw disks. Populate ext4 directly, without mounting it."""
    data, boot = folder / 'data', folder / 'boot'
    run('mkfs.ext4', '-q', '-F', data, '64M')
    start = 130 if efi else 1
    size = 4096 if image else 128
    with boot.open('wb') as disk:
        disk.truncate((start + size + 1) * MIB)
    layout = 'label: gpt\nstart=2048,size=262144,type=U\n' if efi else 'label: dos\n'
    layout += f'start={start * 2048},size={size * 2048},type=' + ('L' if efi else '83,bootable') + '\n'
    run('sfdisk', '--quiet', boot, input=layout.encode())
    if efi:
        esp = folder / 'esp'
        run('mkfs.vfat', '-C', '-F', '32', esp, '131072')
        run('mmd', '-i', esp, '::EFI', '::EFI/BOOT')
        # Only the tool CD boots. The guest ESP holds the removable loader path for inspection.
        loader = folder / 'BOOTX64.EFI'
        run('grub-mkstandalone', '-O', 'x86_64-efi', '-o', loader, 'boot/grub/grub.cfg=/dev/null')
        run('mcopy', '-i', esp, loader, '::EFI/BOOT/')
        run('dd', f'if={esp}', f'of={boot}', 'bs=1M', 'seek=1', 'conv=notrunc', 'status=none')
    else:
        with boot.open('r+b') as disk:
            disk.write(b'GRUB')
    tree = folder / 'tree'
    (tree / 'bin').mkdir(parents=True)
    (tree / 'etc').mkdir()
    (tree / 'etc/os-release').write_text('ID=debian\nVERSION_ID=13\n')
    (tree / 'etc/hostname').write_text('$(touch /run/unexpected)\n')
    dirty = efi and not image
    root = '/dev/sdb2' if dirty else '/dev/sda2' if efi else '/dev/sda1'
    fstab = f'{root} / ext4 defaults 0 1\n'
    if efi and image:
        fstab += '/dev/sda1 /boot/efi vfat defaults 0 2\n'
    (tree / 'etc/fstab').write_text(fstab)
    path, contents = profile
    target = tree / path
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(contents)
    if image:
        # A full Debian system with a packaged kernel and initramfs. Use the already pinned root.
        # mkfs writes only the disposable file, not a device. The ISO is never in this volume.
        container = subprocess.check_output(['docker', 'create', image], text=True).strip()
        try:
            with subprocess.Popen(['docker', 'export', container], stdout=subprocess.PIPE) as archive:
                run('docker', 'run', '--rm', '--network', 'none', '-i', '-v', f'{folder}:/work', image,
                    'bash', '-euc', '''
                    mkdir /guest
                    tar -xf - -C /guest
                    rm -f /guest/etc/os-release /guest/etc/cloud/cloud-init.disabled /guest/etc/initramfs-tools/scripts/pc-live
                    cp -a /work/tree/etc/. /guest/etc/
                    mkdir -p /guest/boot/grub /guest/boot/efi
                    kernel=$(basename /guest/boot/vmlinuz-*)
                    cat > /guest/boot/grub/grub.cfg <<EOF
set default="0"
menuentry 'Debian' {
    linux /boot/$kernel root=$1 ro
    initrd /boot/initrd.img-${kernel#vmlinuz-}
}
EOF
                    mkfs.ext4 -q -F -d /guest -E offset="$2" /work/boot 4096M
                    ''', 'mkguest', root, str(start * MIB), stdin=archive.stdout)
                assert archive.wait() == 0
        finally:
            run('docker', 'rm', container)
    else:
        run('mkfs.ext4', '-q', '-F', '-d', tree, '-E', f'offset={start * MIB}', boot, f'{size}M')
    if dirty:
        # The non-boot disk is dirty. Inspection must not replay or fix it.
        run('debugfs', '-w', '-R', 'set_super_value state 0', data)
        return [data, boot]
    return [boot, data]


def rpc(stream, command, **args):
    # QEMU can open its socket before the port in the guest has a reader.
    token = time.monotonic_ns()
    packet = json.dumps({'execute': command, 'arguments': args, 'id': token}).encode() + b'\n'
    for _ in range(140 if command == 'guest-ping' else 1):
        stream.write(packet)
        if command == 'guest-ping' and not select.select([stream], [], [], 3)[0]:
            continue
        while True:
            line = stream.readline(131072)
            if not line:
                raise ConnectionError(f'guest agent disconnected during {command}')
            reply = json.loads(line)
            if reply['id'] == token:
                return reply['return']
    raise TimeoutError(command)


def guest_exec(stream, path, *args):
    pid = rpc(stream, 'guest-exec', path=path, arg=list(args), **{'capture-output': True})['pid']
    deadline = time.monotonic() + 2400
    while time.monotonic() < deadline:
        status = rpc(stream, 'guest-exec-status', pid=pid)
        if status['exited']:
            assert not status.get('out-truncated') and not status.get('err-data'), status
            return status
        time.sleep(1)
    raise TimeoutError(path)


def execute(stream, command):
    request = (HERE / 'samples' / (command + '.in.json')).read_text().strip()
    status = guest_exec(stream, '/usr/local/bin/pc-migrate', command, request)
    raw = base64.b64decode(status['out-data'], validate=True)
    assert len(raw) <= 65536 and raw.count(b'\n') == 1
    result = status['exitcode'], json.loads(raw)
    print(command, result, flush=True)
    return result


def efi_entries(stream):
    status = guest_exec(stream, '/usr/bin/efibootmgr', '-v')
    assert status['exitcode'] == 0
    text = base64.b64decode(status['out-data'], validate=True).decode()
    return {num: entry.split() for num, entry in re.findall(r'^Boot([0-9A-Fa-f]{4})(.*)$', text, re.M)}


def runner_stat(path, key):
    try:
        with open(path) as lines:
            return next(line.split()[-1] for line in lines if line.startswith(key))
    except (OSError, StopIteration):
        return 'unknown'


def check(iso, profile, expected, *, efi=False, image=None):
    with tempfile.TemporaryDirectory() as tmp:
        folder = Path(tmp)
        disks = fixture(folder, profile, efi, image)
        if efi and image:
            esp = subprocess.check_output(['sfdisk', '--part-uuid', disks[0], '1'], text=True).strip().lower()
        agent = folder / 'agent.sock'
        # CI mitigation: keep libguestfs off nested KVM, even when the runner exposes SVM without nested paging.
        args = ['qemu-system-x86_64', '-m', '4096', '-smp', '2', '-accel', ACCEL, '-cpu', f'{CPU},vmx=off,svm=off',
                '-qmp', 'stdio',
                '-display', 'none', '-serial', f'file:{folder}/console', '-nic', 'none', '-no-reboot', '-boot', 'order=d,strict=on',
                '-cdrom', iso, '-device', 'virtio-serial', '-chardev', f'socket,path={agent},server=on,wait=off,id=ga',
                '-device', 'virtserialport,chardev=ga,name=org.qemu.guest_agent.0']
        if efi:
            firmware = Path('/usr/share/OVMF')
            shutil.copyfile(firmware / 'OVMF_VARS_4M.fd', folder / 'vars')
            args += ['-drive', f'if=pflash,format=raw,readonly=on,file={firmware}/OVMF_CODE_4M.fd',
                     '-drive', f'if=pflash,format=raw,file={folder}/vars']
        for disk in disks:
            args += ['-drive', f'if=virtio,format=raw,file={disk}' + ('' if image else ',readonly=on')]
        oom_before = runner_stat('/proc/vmstat', 'oom_kill ')
        with (folder / 'qemu').open('wb') as log, socket.socket(socket.AF_UNIX) as sock, \
                subprocess.Popen(args, stdin=subprocess.PIPE, bufsize=0, stdout=log, stderr=subprocess.STDOUT) as vm:
            try:
                # With -no-reboot even a guest reset can exit 0. QMP logs the SHUTDOWN reason.
                vm.stdin.write(b'{"execute":"qmp_capabilities"}\n')
                deadline = time.monotonic() + 120
                while not agent.exists() and vm.poll() is None and time.monotonic() < deadline:
                    time.sleep(0.2)
                sock.settimeout(420)
                sock.connect(str(agent))
                with sock.makefile('rwb', buffering=0) as stream:
                    rpc(stream, 'guest-ping')
                    assert execute(stream, 'inspect') == expected
                    assert guest_exec(stream, '/usr/bin/test', '!', '-e', '/dev/kvm')['exitcode'] == 0
                    if image:
                        if efi:
                            before = efi_entries(stream)
                        assert execute(stream, 'repair') == (0, {'version': 1, 'os': 'linux', 'agent': 'installed'})
                        if efi:
                            after = efi_entries(stream)
                            path = rf'HD(1,GPT,{esp},0x800,0x40000)/File(\EFI\BOOT\BOOTX64.EFI)'
                            assert any(after[key] == ['*', 'Migrated', 'OS', path] for key in after.keys() - before.keys()), after
                        assert execute(stream, 'inspect') == (0, expected[1] | {
                            'nics': [{'name': 'ens33', 'addresses': ['192.0.2.20']}]})
                    elif efi:
                        assert execute(stream, 'repair') == (3, {'version': 1, 'error': 'dirty'})
                    assert guest_exec(stream, '/usr/bin/test', '!', '-e', '/run/unexpected')['exitcode'] == 0
                    for helper in ('rhsrvany.exe', 'pnp_wait.exe'):
                        assert guest_exec(stream, '/usr/bin/test', '-s', '/usr/share/virt-tools/' + helper)['exitcode'] == 0
            except Exception:
                # The agent socket can close just before QEMU exits. Report its own status, not our SIGTERM.
                try:
                    code = vm.wait(timeout=1)
                    print(f'QEMU exit code {code}' if code >= 0 else f'QEMU killed by signal {-code}', file=sys.stderr)
                except subprocess.TimeoutExpired:
                    print('QEMU still running', file=sys.stderr)
                vendor = runner_stat('/proc/cpuinfo', 'vendor_id')
                oom_after = runner_stat('/proc/vmstat', 'oom_kill ')
                print(f'{vendor} {os.uname().release} {ACCEL}, runner oom_kill: {oom_before} -> {oom_after}', file=sys.stderr)
                for name in ('qemu', 'console'):
                    if (folder / name).exists():
                        tail = (folder / name).read_bytes()[-8192:].decode(errors='replace')
                        print(f'{name}:\n{tail}', file=sys.stderr)
                raise
            finally:
                vm.terminate()


def main(iso, image):
    facts = json.loads((HERE / 'samples/inspect.out.json').read_text())
    small = facts | {'cloudInit': False, 'agentInstalled': False}
    check(iso, ('etc/network/interfaces', 'auto ens33\niface ens33 inet static\n address 192.0.2.12/24\n'),
          (0, facts | {'agentInstalled': True}), image=image)
    netplan = ('etc/netplan/guest.yaml', 'network: {version: 2, ethernets: {ens33: {addresses: [192.0.2.12/24]}}}')
    check(iso, netplan, (0, facts | {'agentInstalled': True}), efi=True, image=image)
    check(iso, netplan, (0, small | {'bootDisk': 1, 'clean': False}), efi=True)
    check(iso, ('etc/sysconfig/network-scripts/ifcfg-ens33', 'DEVICE=ens33\nIPADDR=192.0.2.12\nPREFIX=24\n'), (0, small))
    check(iso, ('etc/NetworkManager/system-connections/guest.nmconnection',
                '[connection]\ninterface-name=ens33\n[ipv4]\nmethod=manual\naddress1=192.0.2.12/24\n'), (0, small))
    check(iso, ('etc/netplan/$(false).yaml', 'network: {}'), (3, {'version': 1, 'error': 'unsafe'}))


if __name__ == '__main__':
    main(*sys.argv[1:])
