#!/usr/bin/env python3
"""ProxCloud: take Proxmox's leftover SNAT rules of tenant subnets off this node (docs/cloud-integration.md).

Proxmox writes the way out of a subnet with SNAT as a `post-up iptables ... -A POSTROUTING` line of
/etc/network/interfaces.d/sdn. An SDN apply runs post-up again without post-down, so each apply adds one more copy of
the rule, and the copies stay when the subnet's SNAT is switched off or its network is deleted: the subnet, or the next
one with the same range, keeps its way out. This script keeps one copy of each rule that the file still has, deletes the
others, and ends the translated connections of a subnet that has no rule left.

It touches a rule only when it is exactly in Proxmox's form (-s <subnet> -o <interface> -j SNAT --to-source <address>,
or -j MASQUERADE) and its subnet lies inside a tenant pool given here. It does nothing while an apply runs, when the file is
missing or not Proxmox's, or when it holds a rule for POSTROUTING in another form.

Run by a timer as root on every Proxmox node:
  proxcloud-snat-cleanup.py <tenant pool>...            one pass
  proxcloud-snat-cleanup.py --install <tenant pool>...  write and start the timer for this very file
"""
import ipaddress
import os
import re
import shlex
import subprocess
import sys
from collections import Counter

SDN = "/etc/network/interfaces.d/sdn"
LOCK = "/run/network/.lock"  # ifupdown2's: held while it reloads the network
UNITS = "/etc/systemd/system"
NAME = "proxcloud-snat-cleanup"
FORM = re.compile(r"-A POSTROUTING -s (\S+) -o (\S+) -j (MASQUERADE|SNAT --to-source [\d.]+)")


def parse(line):
    """(subnet, interface, target) of a rule in Proxmox's form, else None."""
    m = FORM.fullmatch(line)
    return (ipaddress.IPv4Network(m[1], strict=False), m[2], m[3]) if m else None


def wanted(sdn):
    """The rules that Proxmox's file puts in."""
    if not re.match(r"#version:\d+\n", sdn):
        raise SystemExit("%s does not start as Proxmox writes it: nothing is changed" % SDN)
    rules = set()
    for line in map(str.strip, sdn.splitlines()):
        if "POSTROUTING" not in line or not re.match(r"(post-)?up\s", line) or re.match(r"\S+\s+ip6tables\s", line):
            continue
        rule = parse(" ".join(shlex.split(line)).removeprefix("post-up iptables -t nat "))
        if not rule:
            raise SystemExit("%s has a rule in a form that is not known: nothing is changed: %s" % (SDN, line))
        rules.add(rule)
    return rules


def plan(live, sdn, pools):
    """[(rule, copies to delete)] and the rules whose subnet has no way out any more, from `iptables -t nat -S POSTROUTING`."""
    want = wanted(sdn)
    have = Counter(r for r in map(parse, live.splitlines()) if r and any(r[0].subnet_of(p) for p in pools))
    extra = [(r, n - (r in want)) for r, n in have.items() if n > (r in want)]
    return extra, [r for r, _ in extra if r[0] not in {w[0] for w in want}]


def applying():
    """Whether ifupdown2 holds its lock. Only looked at: to take it, even for a moment, could make an apply fail."""
    try:
        st = os.stat(LOCK)
    except FileNotFoundError:
        return False
    with open("/proc/locks") as f:
        return " %02x:%02x:%d " % (os.major(st.st_dev), os.minor(st.st_dev), st.st_ino) in f.read()


def clean(pools):
    if applying():
        return
    # The rules first, the file second: Proxmox writes the file before it adds a rule, so a rule seen here that has no line
    # there is old. An apply that starts now only adds copies of its own, and no more are deleted than were counted.
    live = subprocess.run(["iptables", "-w", "-t", "nat", "-S", "POSTROUTING"], capture_output=True, text=True, check=True).stdout
    try:
        with open(SDN) as f:
            sdn = f.read()
    except FileNotFoundError:
        return
    extra, closed = plan(live, sdn, pools)
    failed = False
    for (net, dev, target), copies in extra:
        cmd = ["iptables", "-w", "-t", "nat", "-D", "POSTROUTING", "-s", str(net), "-o", dev, "-j", *target.split()]
        for _ in range(copies):
            failed |= subprocess.run(cmd).returncode != 0
        print("deleted %d of: -s %s -o %s -j %s" % (copies, net, dev, target))
    for net, _, target in closed:
        # Only connections that this rule translated: not those between servers, nor to the platform. 1 = there were none.
        by = ["--reply-dst", target.split()[-1]] if target.startswith("SNAT") else ["--src-nat"]
        subprocess.run(["conntrack", "-D", "--orig-src", str(net), *by], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    if failed:
        raise SystemExit("not every rule could be deleted; the next pass tries again")


def install(pools):
    files = {
        "service": "[Unit]\nDescription=ProxCloud: remove leftover SNAT rules of tenant subnets\n\n"
                   "[Service]\nType=oneshot\nExecStart=/usr/bin/python3 %s %s\n"
                   % (os.path.abspath(__file__), " ".join(map(str, pools))),
        "timer": "[Unit]\nDescription=Remove leftover SNAT rules of tenant subnets every 30 seconds\n\n"
                 "[Timer]\nOnBootSec=30s\nOnUnitActiveSec=30s\nAccuracySec=5s\n\n[Install]\nWantedBy=timers.target\n",
    }
    for kind, text in files.items():
        path = "%s/%s.%s" % (UNITS, NAME, kind)
        with open(path, "a+") as f:
            f.seek(0)
            if f.read() != text:
                f.truncate(0)
                f.write(text)
                print("written: " + path)
    for args in (["daemon-reload"], ["enable", "--quiet", NAME + ".timer"], ["restart", NAME + ".timer"],
                 ["start", NAME + ".service"]):
        subprocess.run(["systemctl", *args], check=True)


def main(args):
    run = install if args[:1] == ["--install"] else clean
    # Not strict: the installer and the portal take a pool such as 10.100.0.1/16 too.
    pools = [ipaddress.IPv4Network(a, strict=False) for a in (args[1:] if run is install else args)]
    if not pools:
        raise SystemExit("usage: %s.py [--install] <tenant pool>..." % NAME)
    run(pools)


if __name__ == "__main__":
    main(sys.argv[1:])
