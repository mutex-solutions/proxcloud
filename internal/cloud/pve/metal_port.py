# Runs only in the port guest. No guest address, Linux bridge or IP routing.
import json
import pathlib
import re
import socket
import subprocess
import sys
import time

mode, mac, wire, ip, gateway, mtu, *blocked = sys.argv[1:]


def run(*args):
    return subprocess.check_output(args, text=True)


def require(ok):
    if not ok:
        sys.exit(1)


def devices():
    return {row['address']: row for row in json.loads(run('ip', '-j', 'addr')) if row['ifname'] != 'lo'}


# install runs from this file. /run is empty after a start, and so are the rules.
if not pathlib.Path('/run/proxcloud-port.py').exists():
    sys.exit(4)
links = devices()
require(set(links) == {mac, wire})
a, b = (links[m]['ifname'] for m in (mac, wire))
# No catch-all redirect: VLANs, IPv6 and non-IP protocols never cross. The
# wire's source address checks run on every frame, even on established flows.
rules = [
    (b, 1, 'ip', 'ip_proto udp src_port 67', None),
    (b, 2, 'ip', f'src_mac {mac} src_ip {ip}', a),
    (b, 3, 'arp', f'src_mac {mac} arp_sha {mac} arp_sip {ip}', a),
    (a, 1, 'ip', f'dst_mac {mac} dst_ip {ip}', b),
    (a, 2, 'arp', f'arp_tip {ip}', b),
]
# Cluster APIs of former bindings: every packet to them, also a fragment, before anything is let through.
drops = [(b, 1, 'ip', f'dst_ip {addr}', None) for addr in blocked]
if mode == 'install':
    # Masked, not only stopped: newer systemd has more sockets that start it again at once, and it puts IPv6 back on.
    subprocess.run(['systemctl', 'mask', '--runtime', '--now', 'systemd-networkd.service', 'systemd-networkd.socket'], check=False)
    run('sysctl', '-qw', 'net.ipv6.conf.all.disable_ipv6=1', 'net.ipv4.ip_forward=0')
    for dev in (a, b):
        run('ip', 'addr', 'flush', 'dev', dev)
        run('ip', 'link', 'set', dev, 'mtu', mtu, 'up', 'promisc', 'on')
        subprocess.run(['tc', 'qdisc', 'del', 'dev', dev, 'clsact'], check=False)
        run('tc', 'qdisc', 'add', 'dev', dev, 'clsact')
    for dev, pref, proto, keys, target in drops + rules:
        action = ['mirred', 'egress', 'redirect', 'dev', target] if target else ['drop']
        run('tc', 'filter', 'add', 'dev', dev, 'ingress', 'protocol', proto, 'pref', str(pref),
            'flower', *keys.split(), 'action', *action)
    links = devices()


def block(row):
    # The address that a filter of the wire drops, whatever the port. The rule against DHCP has none.
    found = re.search(r'(?m)^\s*dst_ip (\S+?)(?:/32)?\s*$', row)
    if found and row.startswith('protocol ip pref 1 flower ') and 'gact action drop' in row and row.count('action order') == 1:
        return found[1]


blocks = []
require(run('sysctl', '-n', 'net.ipv4.ip_forward').strip() == '0')
for link in links.values():
    dev = link['ifname']
    require(not link.get('addr_info') and not link.get('master') and link['mtu'] == int(mtu))
    require({'UP', 'PROMISC'} <= set(link['flags']))
    require(pathlib.Path('/proc/sys/net/ipv6/conf', dev, 'disable_ipv6').read_text().strip() == '1')
    # tc prints one header and one handle per flower, with the keys and
    # action on following lines. Inspect the kernel, not the unit file.
    text = run('tc', 'filter', 'show', 'dev', dev, 'ingress').lower()
    filters = [f for f in re.split(r'(?m)^filter ', text) if ' handle ' in f]
    if dev == b:
        blocks = [block(f) for f in filters if block(f)]
        filters = [f for f in filters if not block(f)]
    want = [rule for rule in rules if rule[0] == dev]
    require(len(filters) == len(want) and not run('tc', 'filter', 'show', 'dev', dev, 'egress').strip())
    for row, (_, pref, proto, keys, target) in zip(filters, want):
        require(row.startswith(f'protocol {proto} pref {pref} flower ') and row.count('action order') == 1)
        fields = keys.split()
        for k, v in zip(fields[::2], fields[1::2]):
            require(re.search(r'(?m)^\s*' + k + ' ' + re.escape(v) + r'(?:/32)?\s*$', row))
        require(f'mirred (egress redirect to device {target.lower()})' in row if target else 'gact action drop' in row)

if mode == 'check' and sorted(blocks) != sorted(blocked):
    sys.exit(3)  # everything else is as it must be

if mode == 'seen':
    # Bounded wire-side delivery check. Inspect only Ethernet/IPv4 or ARP
    # headers for this assignment; never return or save frames or payloads.
    machine = reply = False
    hw, addr, gw = bytes.fromhex(mac.replace(':', '')), socket.inet_aton(ip), socket.inet_aton(gateway)
    with socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(3)) as sock:
        sock.bind((b, 0))
        until = time.monotonic() + 5
        while not (machine and reply):
            left = until - time.monotonic()
            if left <= 0:
                break
            sock.settimeout(left)
            try:
                frame, peer = sock.recvfrom(42)
            except TimeoutError:
                break
            if frame[12:14] == b'\x08\x00' and len(frame) >= 34 and frame[14] >> 4 == 4:
                src, dst = frame[26:30], frame[30:34]
            elif (frame[12:20] == bytes.fromhex('0806000108000604') and len(frame) == 42
                  and frame[22:28] == frame[6:12] and frame[20:22] in (b'\x00\x01', b'\x00\x02')):
                if peer[2] == socket.PACKET_OUTGOING and (frame[21] != 2 or frame[32:38] != hw):
                    continue
                src, dst = frame[28:32], frame[38:42]
            else:
                continue
            if peer[2] == socket.PACKET_OUTGOING:
                reply |= frame[:6] == hw and src == gw and dst == addr
            else:
                machine |= frame[6:12] == hw and src == addr
    print(int(machine), int(reply))
