import json
import subprocess
import sys


def pmg(verb, path, **params):
    args = ['pmgsh', verb, '/config/' + path]
    for key, value in params.items():
        args.extend(('--' + key, str(value)))
    out = subprocess.check_output(args, text=True)
    return json.loads(out) if verb == 'get' else None


def settings(path, **want):
    current = pmg('get', path)
    changes = {key: val for key, val in want.items() if str(current.get(key)) != str(val)}
    if changes:
        pmg('set', path, **changes)


def named(items, name):
    match, = (item for item in items if item['name'] == name)
    return match


domain, mailbox, accept = sys.argv[1:]
limit = 25 * 1024 * 1024
# SPF is evaluated by SpamAssassin with DKIM, not by Postfix before DATA.
settings('mail', relay=mailbox, relayprotocol='smtp', relayport=25, relaynomx=1,
         ext_port=25, int_port=26, tls=1, verifyreceivers=550, before_queue_filtering=1,
         maxsize=limit, spf=0, greylist=0, greylist6=0, ndr_on_block=0, dwarning=4,
         # A mail still without a virus scan then gets a temporary error, see custom-check.
         **{'queue-lifetime': 5, 'filter-timeout': 120})
settings('spam', rbl_checks=1, maxspamsize=limit)
settings('admin', dailyreport=0, clamav=1, custom_check=1, custom_check_path='/usr/local/bin/pmg-custom-check')
if domain not in {row['domain'] for row in pmg('get', 'domains')}:
    pmg('create', 'domains', domain=domain)
network = mailbox + '/32'
managed_peer = 'Mail app mailbox'
networks = pmg('get', 'mynetworks')
if network not in {row['cidr'] for row in networks}:
    pmg('create', 'mynetworks', cidr=network, comment=managed_peer)
for row in networks:
    if row['cidr'] != network and row.get('comment') == managed_peer:
        pmg('delete', 'mynetworks/' + row['cidr'])

rules = pmg('get', 'ruledb/rules')
actions = pmg('get', 'ruledb/action/objects')


def rule(name, *, active=1, action_names=None):
    row = named(rules, name)
    path = f"ruledb/rules/{row['id']}"
    if action_names is not None:
        want = {int(named(actions, action)['ogroup']) for action in action_names}
        have = {action['id'] for action in row.get('action', [])}
        for oid in sorted(want - have):
            pmg('create', path + '/action', ogroup=oid)
        for oid in sorted(have - want):
            pmg('delete', f'{path}/action/{oid}')
    if int(row['active']) != active:
        pmg('set', path + '/config', active=active)


rule('Block Viruses', action_names=['Block'])
rule('Virus Alert', action_names=['Block', 'Notify Sender'])
rule('Block Spam (Level 10)', action_names=['Block'])
rule('Modify Header', active=0)  # only score >= 3 should add a Junk mark
rule('Quarantine/Mark Spam (Level 3)', action_names=['Modify Spam Level'])
rule('Quarantine/Mark Spam (Level 5)', active=0)
rule('Quarantine Office Files', active=0)
rule('Block outgoing Spam', action_names=['Block', 'Notify Sender'])

# The shipped filter rule uses this Who group, not the SMTP (greylisting)
# welcomelist API. The form is the source of truth for its entries.
welcome = named(pmg('get', 'ruledb/who'), 'Welcomelist')
path = f"ruledb/who/{welcome['id']}"
wanted = set()
for entry in accept.lower().split():
    sender_domain = entry.rsplit('@', 1)[-1]
    if sender_domain == domain or sender_domain.endswith('.' + domain):
        print('Ignored a welcome entry in the mail domain: senders must authenticate.', file=sys.stderr)
    else:
        wanted.add(('email' if '@' in entry else 'domain', entry))
for row in pmg('get', path + '/objects'):
    item = next(((kind, row[kind].lower()) for kind in ('email', 'domain') if kind in row), None)
    if item in wanted:
        wanted.remove(item)
    elif item is not None:
        pmg('delete', f"{path}/objects/{row['id']}")
    else:
        raise SystemExit('The mail gateway welcome list contains an unmanaged rule.')
for kind, entry in sorted(wanted):
    pmg('create', path + '/' + kind, **{kind: entry})
