"""Validate the declared management topology before making changes."""
import re
from collections.abc import Mapping
from ipaddress import IPv4Address, IPv4Interface, IPv4Network

PVE_NODE = re.compile(r'[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?')
PREFIX = re.compile(r'[0-9]{1,2}')
THIS_NETWORK = IPv4Network('0.0.0.0/8')


def _name(value):
    return isinstance(value, str) and bool(value) and value == value.strip() and value.isprintable()


def _ssh_host_name(value):
    return _name(value) and not any(c.isspace() for c in value)


def _with_prefix(value):
    return isinstance(value, str) and PREFIX.fullmatch(value.partition('/')[2]) is not None


def _three(values):
    return isinstance(values, (list, tuple)) and len(values) == 3


def _usable(address, subnet):
    return (address in subnet and address not in (subnet.network_address, subnet.broadcast_address)
            and not (address.is_multicast or address.is_loopback or address in THIS_NETWORK
                     or address.is_link_local or address.is_reserved))


def _address(value):
    if not isinstance(value, str):
        raise ValueError('expected an IPv4 address literal')
    return IPv4Address(value)


def _reservation(value):
    """Parse a declared address, strict CIDR or inclusive first-last range."""
    if not isinstance(value, str):
        raise ValueError('expected an IPv4 address, CIDR or range')
    if '-' in value:
        first, _, last = value.partition('-')
        lo, hi = _address(first.strip()), _address(last.strip())
        if lo > hi:
            raise ValueError('range ends before it starts')
        return lo, hi
    if '/' in value:
        if not _with_prefix(value):
            raise ValueError('expected a numeric IPv4 prefix')
        network = IPv4Network(value)
        return network.network_address, network.broadcast_address
    address = _address(value)
    return address, address


def ha_inventory_problem(mgmt, ssh_hosts=None, reserved=None):
    """Return the first problem with the declared inputs, or an empty string.

    `ssh_hosts` maps mgmt group names to explicit management CIDRs and domain
    labels. `reserved` optionally maps names to known address reservations.
    Neither the labels nor a successful result establish live placement,
    address availability, or support for enabling HA.
    """
    if not isinstance(mgmt, Mapping):
        return 'mgmt must be a mapping'
    mode = mgmt.get('ha', 'off')
    if isinstance(mode, str):
        mode = mode.lower()
    if mode is False or mode in ('off', 'false'):
        return ''
    if mode is not True and mode not in ('database', 'on', 'true'):
        return 'mgmt.ha must be off, database or on'

    placement = mgmt.get('placement')
    if placement == 'pve-vm':
        vm = mgmt.get('vm')
        if not isinstance(vm, Mapping) or not isinstance(vm.get('servers'), int) or vm['servers'] != 3:
            return 'mgmt.vm.servers must explicitly be 3'
        domains, interfaces = vm.get('nodes'), vm.get('ips')
        if (not _three(domains) or not all(isinstance(node, str) and PVE_NODE.fullmatch(node) for node in domains)
                or len({node.lower() for node in domains}) != 3):
            return 'mgmt.vm.nodes must declare exactly three distinct Proxmox node names (short hostname labels)'
        address_field = 'mgmt.vm.ips'
    elif placement == 'ssh':
        if (not isinstance(ssh_hosts, Mapping) or len(ssh_hosts) != 3
                or any(not _ssh_host_name(host) or not isinstance(values, Mapping) for host, values in ssh_hosts.items())):
            return 'need three inventory management hosts with declared failure domains and management addresses'
        domains = [values.get('failure_domain') for values in ssh_hosts.values()]
        if not all(_name(name) for name in domains) or len(set(domains)) != 3:
            return 'SSH host failure_domain labels must declare exactly three distinct failure domains'
        interfaces = [values.get('management_cidr') for values in ssh_hosts.values()]
        address_field = 'SSH host management_cidr'
    else:
        return 'mgmt.placement must be ssh or pve-vm'

    if not _three(interfaces):
        return f'{address_field} must declare exactly three management IPv4 addresses with CIDR prefixes'
    if not all(_with_prefix(value) for value in interfaces):
        return f'{address_field} needs IPv4 interface CIDRs such as 192.0.2.31/24'
    try:
        interfaces = [IPv4Interface(value) for value in interfaces]
    except ValueError:
        return f'{address_field} needs valid IPv4 interface CIDRs'
    subnet = interfaces[0].network
    addresses = {entry.ip for entry in interfaces}
    if (len(addresses) != 3 or any(entry.network != subnet or not _usable(entry.ip, subnet) for entry in interfaces)):
        return f'{address_field} must have three distinct usable management addresses on one IPv4 subnet'

    used = dict.fromkeys(addresses, 'a declared management address')
    if placement == 'pve-vm':
        try:
            gateway = _address(vm.get('gateway'))
        except ValueError:
            return 'mgmt.vm.gateway must be a literal IPv4 address'
        if not _usable(gateway, subnet) or gateway in used:
            return 'mgmt.vm.gateway must be a usable address on the management subnet distinct from the management addresses'
        used[gateway] = 'mgmt.vm.gateway'

    if reserved is not None and not isinstance(reserved, Mapping):
        return 'address reservations must be a mapping of names to IPv4 addresses, CIDRs or ranges'
    reservations = []
    for name, value in (reserved or {}).items():
        if not _name(name):
            return 'each declared address reservation needs a non-blank name'
        try:
            lo, hi = _reservation(value)
        except ValueError:
            return f'address reservation {name} must be an IPv4 address, a network CIDR with a numeric prefix or an ordered first-last range'
        reservations.append((name, lo, hi))

    for key in ('vip', 'gateway_vip'):
        field = f'mgmt.{key}'
        try:
            address = _address(mgmt.get(key))
        except ValueError:
            return f'{field} must be a literal IPv4 address without a prefix'
        if not _usable(address, subnet):
            return f'{field} must be a usable address on the management subnet {subnet}'
        if address in used:
            return f'{field} overlaps {used[address]}'
        for name, lo, hi in reservations:
            if lo <= address <= hi:
                return f'{field} overlaps declared {name}'
        used[address] = field
    return ''


def inventory_check(mgmt, members, hostvars):
    """Only project the two host variables needed here, never serialize hostvars."""
    ssh_hosts = None
    if isinstance(mgmt, Mapping) and mgmt.get('placement') == 'ssh':
        ssh_hosts = {name: {key: hostvars[name].get(key) for key in ('failure_domain', 'management_cidr')}
                     for name in members}
    reserved = mgmt.get('reserved_addresses', {}) if isinstance(mgmt, Mapping) else None
    return ha_inventory_problem(mgmt, ssh_hosts, reserved)


class FilterModule:
    def filters(self):
        return {'pc_mgmt_ha_inventory_problem': ha_inventory_problem, 'pc_mgmt_ha_check': inventory_check}
