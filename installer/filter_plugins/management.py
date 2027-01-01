"""Management preflight and k3s config decisions, without remote writes."""
import re
import shlex
from collections import Counter

from ansible.errors import AnsibleFilterError


def answers(hosts, hostvars):
    return {host: reply for host in hosts
            if (reply := hostvars[host].get('pc_mgmt_response', {})).get('state')}


def ha_members_ready(hosts, replies, join=False, unused_host=''):
    if len(hosts) != 3:
        return False
    states = {host: replies.get(host, {}).get('state') for host in hosts}
    if unused_host:  # A free VM ID can stand in for a probe only before stage 25 creates it.
        return join and unused_host in states and states[unused_host] is None and list(states.values()).count('ready') == 2
    return (all(state == 'ready' for state in states.values())
            or join and Counter(states.values()) == {'ready': 2, 'fresh': 1})


CLOCK_ADVICE = ('; name time servers that answer in proxcloud.mgmt.ntp_servers and set the clocks by hand as in '
                'installer/ha-inventory.md, Time')


def clock_problem(hosts, replies):
    skew = _clock_skew(hosts, replies)
    # A fresh server gets its time settings from stage 30, which comes after this check.
    unsynced = [h for h in hosts if replies.get(h, {}).get('synced') is False and replies[h].get('state') != 'fresh']
    problems = [skew] if skew else []
    if unsynced:
        problems.append('the clock is not synchronised on ' + ', '.join(unsynced))
    if unsynced or 'differ by more' in skew:
        return '; '.join(problems) + CLOCK_ADVICE
    return skew


def _clock_skew(hosts, replies):
    if len(hosts) < 2:
        return ''
    if any('clock' not in replies.get(host, {}) for host in hosts):
        return 'cannot verify clock skew: not all management servers supplied a clock sample'
    # Offset bounds include the entire command RTT. Compare different servers, not a clock with itself.
    bounds = [replies[host]['clock'] for host in hosts]
    pairs = [(a, b) for i, a in enumerate(bounds) for j, b in enumerate(bounds) if i != j]
    if max(a[0] - b[1] for a, b in pairs) > 250_000_000:
        return 'management server clocks differ by more than 250 ms'
    if max(a[1] - b[0] for a, b in pairs) > 250_000_000:
        return 'cannot verify the 250 ms clock bound over SSH; check synchronization or retry on a lower-latency path'
    return ''


def failure_domain_problem(vm_config, storages, redundant):
    nodes = [vm['node'] for vm in vm_config]
    if len(nodes) != 3 or not all(nodes) or len(set(nodes)) != 3:
        return 'need three management VMs on different Proxmox nodes'
    storage_by_id = {s['storage']: s for s in storages}
    used = Counter()
    for vm in vm_config:
        stores = vm['stores']
        if not stores or any(s not in storage_by_id for s in stores):
            return 'cannot verify storage for all management VM disks'
        used.update(set(stores))
    shared_types = {'nfs', 'cifs', 'rbd', 'cephfs', 'iscsi', 'iscsidirect', 'glusterfs', 'zfs'}
    for name, count in sorted(used.items()):
        s = storage_by_id[name]
        if count > 1 and (str(s.get('shared', '0')).lower() in ('1', 'true') or s.get('type') in shared_types) and redundant is not True:
            return f'management VM disks share {name}; set mgmt.vm.storage_redundant: true only if that storage is redundant'
    return ''


def vm_disks(config):
    if not isinstance(config, dict):  # Proxmox answers an error with data: null
        return []
    return [str(volume).partition(',')[0].partition(':')[0].removeprefix('file=')
            for slot, volume in config.items()
            if re.fullmatch(r'(?:scsi|sata|virtio|ide)\d+|efidisk0|tpmstate0', slot)
            and 'media=cdrom' not in str(volume)]


EXEC_START = r'^ExecStart=[^\n]*(?:(?<=\\)\n[^\n]*)*'


def k3s_flags(args):
    """Convert long k3s options to YAML values; preserve repeated flags and quoted values."""
    flags = {}
    words = iter(shlex.split(args))
    word = next(words, None)
    while word is not None:
        key, sep, value = word.removeprefix('--').partition('=')
        if not word.startswith('--') or not key or not re.fullmatch(r'[a-z0-9][a-z0-9-]*', key):
            raise AnsibleFilterError('k3s_extra_args needs long k3s options (--name value or --name=value)')
        word = next(words, None)
        if not sep:
            if word is None or word.startswith('--'):
                value = True
            else:
                value, word = word, next(words, None)
        if key in flags:
            flags[key] = (flags[key] if isinstance(flags[key], list) else [flags[key]]) + [value]
        else:
            flags[key] = value
    return flags


def k3s_options(args, address):
    flags = k3s_flags(args)
    if flags.keys() & {'server', 'token', 'token-file', 'cluster-init', 'cluster-reset', 'cluster-reset-restore-path',
                       'data-dir', 'datastore-endpoint', 'config'}:
        raise AnsibleFilterError('k3s_extra_args cannot override the installer-managed datastore, bootstrap or join options')
    sans = flags.pop('tls-san', [])
    return {'write-kubeconfig-mode': '600', **flags, 'tls-san': [address] + (sans if isinstance(sans, list) else [sans])}


def legacy_flags(unit):
    match = re.search(EXEC_START, unit, re.MULTILINE)
    if not match:
        return {}
    prefix = re.match(r'ExecStart=\s*\S+\s+server\b', match[0].replace('\\\n', ' '))
    if not prefix:
        raise AnsibleFilterError('the existing k3s unit does not run k3s server')
    flags = k3s_flags(prefix.string[prefix.end():])
    # Existing embedded etcd membership takes precedence over all three launch options.
    return {k: ([v] if k == 'tls-san' and not isinstance(v, list) else v) for k, v in flags.items()
            if k not in ('server', 'token', 'cluster-init')}


class FilterModule:
    def filters(self):
        return {'pc_mgmt_answers': answers, 'pc_mgmt_ha_members_ready': ha_members_ready, 'pc_mgmt_clock_problem': clock_problem,
                'pc_mgmt_failure_domain_problem': failure_domain_problem, 'pc_mgmt_vm_disks': vm_disks,
                'pc_k3s_options': k3s_options, 'pc_k3s_legacy_flags': legacy_flags}
