#!/usr/bin/env python3
"""Find where each GPU sits in this Proxmox node, for ProxCloud to place servers with several GPUs.

Run as root on every node with GPUs, once, and again after a card, a firmware setting or a mapping changed:

    python3 gpu-scan.py            # read only: one line per card, what is wrong with it, and what --apply would write
    python3 gpu-scan.py --apply    # writes the result into the description of the cards' mapping entries

It writes nothing else: no mapping is made, renamed or removed, and no VM or card is touched. Text of your own in a
description stays, only the part from "proxcloud" on is replaced. A card without a mapping is printed with the command
that makes one. Needs python3 and pvesh, which a Proxmox node has.

A card for servers has a mapping of its own. A mapping whose id begins with "k8s-" holds the cards for Kubernetes nodes,
many on one node, one entry per card.
"""
import argparse
import glob
import json
import os
import re
import subprocess
import sys

SYS, PVE = "/sys", "/etc/pve"
NVIDIA = "0x10de"
CLASSES = ("0x0300", "0x0302", "0x0380", "0x1200")  # VGA, 3D, other display, accelerator (AMD Instinct is one of the last two)
POOL = "k8s-"  # how the id of a mapping for Kubernetes nodes begins: Proxmox has no field for what the portal's gpus say
OURS = re.compile(r"(^| )proxcloud( [a-z]+=\S*)+")


def read(*path):
    try:
        with open(os.path.join(*path), errors="replace") as f:
            return f.read().strip()
    except OSError:
        return ""


def norm(addr):
    """0000:16:00, 16:00.0 and 0000:16:00.0 are one card."""
    addr = addr.strip().lower()
    if addr.count(":") == 1:
        addr = "0000:" + addr
    return addr if "." in addr else addr + ".0"


def package(cpu):
    return read(SYS, f"devices/system/cpu/cpu{cpu}/topology/physical_package_id")


def packages():
    return {p for p in map(read, glob.glob(f"{SYS}/devices/system/cpu/cpu[0-9]*/topology/physical_package_id")) if p}


def socket_of(numa):
    """The CPU socket of a NUMA node; "?" when the firmware does not say and there are several."""
    if numa.isdigit():
        first = re.match(r"\d+", read(SYS, f"devices/system/node/node{numa}/cpulist"))
        if first and package(first.group()):
            return package(first.group())
    all_ = packages()
    return all_.pop() if len(all_) == 1 else "?"


def link(dev, parent):
    """The best link the card AND its slot take, as <GT/s>x<lanes>. The speed now is lower while a card idles, so the
    maxima of both ends count; lanes do not idle, so those in use show a slot wired with fewer than it has room for."""
    speeds, lanes = [], []
    for d in (dev, parent):
        m = re.match(r"[\d.]+", read(d, "max_link_speed"))
        if m:
            speeds.append(float(m.group()))
        lanes.append(read(d, "max_link_width"))
    lanes = [int(n) for n in lanes + [read(dev, "current_link_width")] if n.isdigit() and 0 < int(n) <= 32]
    return f"{min(speeds):.1f}x{min(lanes)}" if speeds and lanes else ""


def fields(entry):
    return dict(kv.split("=", 1) for kv in entry.split(",") if "=" in kv)


def vm_devices():
    """(vmid, made by ProxCloud, mapping id or "", addresses) of each device passed through on this node."""
    out = []
    for path in glob.glob(f"{PVE}/local/qemu-server/*.conf"):
        conf = {}
        for line in read(path).splitlines():
            if line.startswith("["):  # snapshots
                break
            key, _, value = line.partition(": ")
            conf[key] = value
        if conf.get("template") == "1":
            continue
        ours = "proxcloud" in re.split(r"[;, ]", conf.get("tags", ""))
        for key, value in conf.items():
            if re.fullmatch(r"hostpci\d+", key):
                f = fields(value)
                host = f.get("host", value.split(",")[0] if "=" not in value.split(",")[0] else "")
                out.append((os.path.basename(path)[:-5], ours, f.get("mapping", ""), [norm(a) for a in host.split(";") if a]))
    return out


def pvesh(*args):
    return subprocess.run(["pvesh", *args], check=True, stdout=subprocess.PIPE, universal_newlines=True).stdout


def scan(mappings, node):
    """The GPUs of this node: every NVIDIA one, and any other a mapping names."""
    mapped = {}  # address -> mapping ids
    for m in mappings:
        for entry in m["map"]:
            f = fields(entry)
            if f.get("node") == node:
                for a in f.get("path", "").split(";"):
                    mapped.setdefault(norm(a), []).append(m["id"])
    # address -> the VMs ProxCloud does not know of: those that have the card, and those that have it by a mapping for
    # Kubernetes only. The portal counts the latter itself while they are there, so to it they refuse the card to servers alone.
    held, by_pool = {}, {}
    for vmid, ours, mapping, addrs in vm_devices():
        if not ours:
            pool = mapping.startswith(POOL)
            named = [a for a, ids in mapped.items() if mapping in ids]
            # Of several cards for Kubernetes the VM has one, and only Proxmox knows which, so none is marked. But a card that
            # another mapping names too could go to a server by that one.
            if pool and len(named) > 1:
                named = [a for a in named if set(mapped[a]) != {mapping}]
            for a in addrs + named:
                (by_pool if pool else held).setdefault(a, []).append(vmid)

    def gpu(d):
        """A GPU to hand out. The display of the board is none, unless a mapping names it."""
        return read(d, "class").startswith(CLASSES) and (read(d, "vendor") == NVIDIA or os.path.basename(d) in mapped)

    cards = []
    for d in sorted(glob.glob(f"{SYS}/bus/pci/devices/*"), key=lambda d: (len(d), d)):
        addr = os.path.basename(d)
        if not gpu(d) or os.path.exists(f"{d}/physfn"):
            continue
        real = os.path.realpath(d)
        group = os.path.basename(os.path.realpath(f"{d}/iommu_group")) if os.path.exists(f"{d}/iommu_group") else ""
        # In the group with it: other GPUs are cards of their own (with all their functions). A PCI bridge stays with the
        # host, and so does a host bridge: many boards have an empty one beside the root port, without a driver. Anything
        # else would leave the host together with the card.
        member = sorted(glob.glob(f"{d}/iommu_group/devices/*"))
        peers = {os.path.basename(o).rpartition(".")[0] for o in member if gpu(o)}
        others = [f"{os.path.basename(o)} (class {read(o, 'class')})" for o in member
                  if os.path.basename(o).rpartition(".")[0] not in peers and not read(o, "class").startswith(("0x0600", "0x0604"))]
        peers.discard(addr.rpartition(".")[0])
        gpus = [os.path.basename(o) for o in member if os.path.basename(o).rpartition(".")[0] in peers and gpu(o)]
        numa, warn, refused = read(d, "numa_node"), [], ""
        socket = socket_of(numa)
        if socket == "?":
            warn.append("the firmware does not say which CPU socket it is on: turn NUMA on")
        if peers:
            warn.append("in one IOMMU group with " + ", ".join(sorted(peers)) + ": only one server can get them, together, and no mapping for "
                        "Kubernetes")
        if others:
            refused = "shared-group"
            warn.append("REFUSED: its IOMMU group also holds " + ", ".join(others) + ". Move the card to another slot")
        if held.get(addr):
            refused = refused or "held-by-vm"
            warn.append("REFUSED: used by VM " + ", ".join(sorted(set(held[addr]))) + ", which ProxCloud did not make")
        if by_pool.get(addr):
            refused = refused or "held-by-name"
            warn.append("REFUSED to servers: used by VM " + ", ".join(sorted(set(by_pool[addr]))) + ", which ProxCloud did not make")
        ids = {k: read(d, k)[2:] for k in ("vendor", "device", "subsystem_vendor", "subsystem_device")}
        entry = f"node={node},path={addr},id={ids['vendor']}:{ids['device']}"
        if ids["subsystem_vendor"]:
            entry += f",subsystem-id={ids['subsystem_vendor']}:{ids['subsystem_device']}"
        if group:
            entry += f",iommugroup={group}"
        best = link(d, os.path.dirname(real))
        text = f"proxcloud socket={socket} numa={numa or '?'}" + (f" link={best}" if best else "")
        text += (f" refused={refused}" if refused else "") + " at=" + os.path.relpath(real, f"{SYS}/devices")
        cards.append({"addr": addr, "group": group, "socket": socket, "link": best, "warn": warn, "text": text, "entry": entry,
                      "mappings": mapped.get(addr, []), "peers": gpus})
    return cards


def described(entry, text):
    """The map entry with text in place of what an earlier scan wrote, after the operator's own words."""
    f = fields(entry)
    own = OURS.sub("", f.get("description", "")).strip()
    f["description"] = f"{own} {text}".strip()
    return ",".join(f"{k}={v}" for k, v in f.items())


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--apply", action="store_true", help="write the descriptions")
    args = ap.parse_args()
    if not os.listdir(f"{SYS}/kernel/iommu_groups"):
        sys.exit("This node has no IOMMU groups, so no card can be passed through. Turn on VT-d (Intel) or AMD-Vi (AMD) in the\n"
                 "firmware; on Intel with an older kernel also add intel_iommu=on to the kernel command line. Then reboot.")
    node = os.uname().nodename.split(".")[0]
    mappings = json.loads(pvesh("get", "/cluster/mapping/pci", "--output-format", "json"))
    cards = scan(mappings, node)
    print(f"{node}: {len(cards)} GPU(s), {len(packages())} CPU socket(s)")
    for c in cards:
        print(f"{c['addr']}  socket {c['socket']}  IOMMU group {c['group'] or 'none'}  link {c['link'] or '?'}  mapping "
              f"{', '.join(c['mappings']) or 'none'}")
        for w in c["warn"]:
            print(f"    {w}")
        if len(c["mappings"]) > 1 and any(m.startswith(POOL) for m in c["mappings"]):
            print("    a mapping for Kubernetes has to be the only one that names this card, and once: until then it gives out no card of "
                  "this node. Delete no mapping that a VM still has")
        elif len(c["mappings"]) > 1:
            print("    several mappings name this card: keep one in the provider's gpus, and delete none that a VM still has")
        if not c["mappings"] and " refused=" not in c["text"]:
            print(f"    to offer it: pvesh create /cluster/mapping/pci --id gpu-{node}-{re.sub('[:.]', '', c['addr'])} "
                  f"--map '{c['entry']},description={c['text']}'")
    written = 0
    text = {c["addr"]: c["text"] for c in cards}
    # A server can get the cards of one group together, a Kubernetes node cannot: its mapping also says which others there are,
    # with a mapping or without.
    pooled = {c["addr"]: c["text"] + " peers=" + (";".join(c["peers"]) or "none") for c in cards}
    for m in mappings:
        for e in map(fields, m["map"]):
            for a in e.get("path", "").split(";") if e.get("node") == node else []:
                if not os.path.exists(f"{SYS}/bus/pci/devices/{norm(a)}"):
                    print(f"mapping {m['id']} names {a}, and this node has no such device: the card has moved or is not seated")

        def mine(entry):
            f = fields(entry)
            return f.get("node") == node and any(norm(a) in text for a in f.get("path", "").split(";"))
        entries = [e for e in m["map"] if mine(e)]
        if not entries:
            continue
        pool = m["id"].startswith(POOL)
        if pool:
            for vmid, ours, mapping, _ in vm_devices():
                if mapping == m["id"] and not ours:
                    print(f"mapping {m['id']}: VM {vmid}, which ProxCloud did not make, has a card of it. ProxCloud counts that card only "
                          "if its token may see the VM")
        if pool and any(";" in fields(e)["path"] for e in entries):
            print(f"mapping {m['id']} has an entry that names several devices. It is left as it is: make one entry per card")
            continue
        if not pool and (sum(fields(e).get("node") == node for e in m["map"]) > 1 or ";" in fields(entries[0])["path"]):
            print(f"mapping {m['id']} names several devices of this node, so Proxmox picks one when a VM starts and ProxCloud cannot "
                  "choose. It is left as it is: make one mapping per card")
            continue
        # Read again: the digest is that of the whole mapping file, and each write changes it.
        now = json.loads(pvesh("get", f"/cluster/mapping/pci/{m['id']}", "--output-format", "json")) if args.apply else m
        texts = pooled if pool else text
        new = [described(e, texts[norm(fields(e)["path"])]) if mine(e) else e for e in now["map"]]
        if new == now["map"]:
            continue
        written += 1
        if not args.apply:
            for e in new:
                if e not in now["map"]:
                    print(f"mapping {m['id']}: {fields(e)['description']}")
            continue
        cmd = ["set", f"/cluster/mapping/pci/{m['id']}", "--digest", now["digest"]]
        for e in new:
            cmd += ["--map", e]
        pvesh(*cmd)
        print(f"mapping {m['id']}: written")
    if written and not args.apply:
        print("Nothing was written. Run it again with --apply to write the lines above.")
    elif not written:
        print("The descriptions are up to date.")


if __name__ == "__main__":
    main()
