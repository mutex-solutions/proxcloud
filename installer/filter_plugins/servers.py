"""Keep only the fields the installer needs, never a whole Metal response."""
import ipaddress
import re


def inventory_conflicts(node, address, inventory):
    # A later -i overrides the address from an earlier file. Check each source independently.
    for group in inventory.values():
        if not group:
            continue
        hosts = group.get('hosts') or {}
        if node in hosts and (hosts[node] or {}).get('ansible_host', node) != address:
            return True
        if inventory_conflicts(node, address, group.get('children') or {}):
            return True
    return False


def without_server(inventory, node):
    inventory['all']['children']['pve']['hosts'].pop(node)
    return inventory


def next_server(hosts, pending, groups, hostvars, original, added):
    if pending:
        host = next((h for h in hosts if h['id'] == pending['id']), None)
        if not host or host['state'] in ('cancelled', 'stopped'):
            return {'state': host['state'] if host else 'gone'}
    else:
        host = next((h for h in hosts if h['state'] in ('installed', 'joining', 'testing', 'tested')), None)
        if not host:
            return {}
    server = {k: host[k] for k in ('id', 'node', 'address', 'serial', 'data_mac', 'root_disk', 'state')}
    if not re.fullmatch('[a-zA-Z0-9_-]+', server['id']):
        raise ValueError('Invalid server ID')
    if pending and any(server[k] != pending[k] for k in server if k != 'state'):
        raise ValueError('Server identity changed during join')
    node, address = server['node'], server['address']
    if (not re.fullmatch(r'[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?', node)
            or node in groups or node.lower() == 'localhost' or node in groups.get('mgmt', [])):
        return {'inventory_error': 'Invalid or reserved inventory name'}
    ipaddress.IPv4Address(address)
    if ((node in groups['all'] and hostvars[node].get('ansible_host', node) != address)
            or any(inventory_conflicts(node, address, source) for source in (original, added))):
        return {'inventory_error': 'Another address in the inventory for ' + node}
    members = [name for name in groups.get('pve', []) if name != node]
    if not members:
        return {'inventory_error': 'A cluster member in pve with root SSH is required'}
    if (pending.get('state') in ('installed', 'joining') and not pending.get('join_settled')
            and host['state'] in ('installed', 'joining')):
        # Keep the original member until recovery verifies that it left and revokes the old key.
        server['member'] = pending['member']
    else:
        server['member'] = members[0]
    return server


def inventory(server, first_contact=False):
    entry = {'ansible_host': server['address'], 'ansible_user': 'root'}
    if first_contact:
        entry['ansible_ssh_extra_args'] = '-o StrictHostKeyChecking=accept-new'
    return {'all': {'children': {'pve': {'hosts': {server['node']: entry}}}}}


def other_guests(resources, node):
    """Every server and container on the node that is not a template of pool pc-templates."""
    return sorted(r['vmid'] for r in resources if r['node'] == node
                  and not (r['type'] == 'qemu' and r.get('template') == 1 and r.get('pool') == 'pc-templates'))


class FilterModule:
    def filters(self):
        return {'pc_next_server': next_server, 'pc_server_inventory': inventory, 'pc_other_guests': other_guests,
                'pc_without_server': without_server}
