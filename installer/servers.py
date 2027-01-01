"""One installer-host timer tick. Only the portal decides which step may run."""
import fcntl
import json
import os
import subprocess
import sys
import tempfile
from pathlib import Path


HERE = Path(__file__).resolve().parent
MANAGEMENT = ['playbooks/mgmt-hosts.yml', 'playbooks/mgmt-probe.yml']


def play(site, step, server=None, pc_reason='', **extra):
    args = [str(Path(sys.executable).parent / 'ansible-playbook'), '-i', str(site / 'hosts.yml')]
    if (site / 'servers.yml').exists():
        args += ['-i', str(site / 'servers.yml')]
    if step in ('prepare', 'add-node', 'cleanup', 'test'):
        args += ['-i', str(site / 'generated/server-next.yml')]
    if server:
        extra.update(pc_node=server['node'], pc_join_member=server['member'])
    if step in ('next', 'test', 'wait', 'open', 'stop', 'add-node'):
        args += MANAGEMENT
    if step == 'add-node':
        args.append('playbooks/70-add-node.yml')
        extra['pc_node_closed'] = True
    else:
        args.append('playbooks/72-servers.yml')
    args += ['-e', json.dumps(dict(extra, pc_site_dir=str(site), pc_server_step=step))]
    # A reason is literal text, not an extra var for Ansible to template again.
    env = dict(os.environ, PC_SERVER_REASON=pc_reason, ANSIBLE_CONFIG=str(HERE / 'ansible.cfg'),
               ANSIBLE_HOST_KEY_CHECKING='True', ANSIBLE_NOCOLOR='True', ANSIBLE_STDOUT_CALLBACK='default',
               ANSIBLE_CALLBACK_RESULT_FORMAT='json', ANSIBLE_CALLBACK_FORMAT_PRETTY='False')
    with subprocess.Popen(args, cwd=HERE, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True) as proc:
        lines = proc.stdout
        # Buffer only the idle check and the poll with a hard deadline. Stream long installs as they run.
        if step in ('next', 'wait'):
            try:
                output, _ = proc.communicate(timeout=900 if step == 'wait' else None)
            except subprocess.TimeoutExpired:
                proc.kill()
                raise RuntimeError('server test did not finish in 15 minutes') from None
            if step == 'next' and not proc.returncode and not Path(extra['pc_server_status']).exists():
                return
            lines = output.splitlines(keepends=True)

        # Only assertions and the playbook's sanitized portal message may go back to the portal.
        detail = advice = ''
        for line in lines:
            print(line, end='', flush=True)
            if line.startswith('TASK ['):
                detail = line.removeprefix('TASK [').partition('] ')[0]
            elif line.startswith('fatal: ') and ': FAILED! => {' in line:
                try:
                    result = json.loads(line.partition(': FAILED! => ')[2])
                except ValueError:
                    continue
                if 'assertion' in result or detail == 'Report the portal failure':
                    detail = result.get('msg', detail)
            elif step == 'cleanup' and detail == 'Report the missing QDevice' and line.startswith('ok: [localhost] => {'):
                advice = json.loads(line.partition(' => ')[2])['msg']
        if proc.wait():
            reason = step + ' failed' + (': ' + ' '.join(detail.split()) if detail else '')
            raise RuntimeError(reason[:500])
        return advice


def run(site):
    generated = site / 'generated'
    pending = generated / 'server-next.json'
    inventory = generated / 'server-next.yml'
    previous = json.loads(pending.read_text()) if pending.exists() else {}
    # A power loss can bypass finally between preparing the key and joining.
    interrupted = previous.get('state') in ('installed', 'joining') and not previous.get('join_settled')
    with tempfile.TemporaryDirectory() as tmp:
        status = Path(tmp) / 'state'
        play(site, 'next', pc_server_status=str(status))
        state = status.read_text() if status.exists() else ''
    if state in ('cancelled', 'gone'):
        if interrupted:
            play(site, 'cleanup', previous, pc_cancelled=True)
        inventory.unlink(missing_ok=True)
        pending.unlink(missing_ok=True)
    if state not in ('joining', 'testing', 'tested', 'open'):
        print('No server to join.')
        return 0

    server = json.loads(pending.read_text())
    node = server['node']
    settled = state != 'joining'
    advice = ''
    try:
        if state == 'joining':
            if interrupted:
                play(site, 'cleanup', server, pc_recovering=True)
                server = json.loads(pending.read_text())
            joined = False
            try:
                play(site, 'prepare', server)
                play(site, 'add-node', server)
                joined = True
            finally:
                advice = play(site, 'cleanup', server, pc_check_qdevice=not joined) or ''
                settled = True
            play(site, 'test', server)
        if state in ('joining', 'testing'):
            play(site, 'wait', server)
        if state != 'open':
            play(site, 'open', server)
        play(site, 'finish', server)
        inventory.unlink(missing_ok=True)
        pending.unlink()
    except (RuntimeError, OSError) as exc:
        reason = f"{node}: {exc if isinstance(exc, RuntimeError) else 'installer file or program error'}"
        reason = reason[:499 - len(advice)] + ' ' + advice if advice else reason[:500]
        print(reason)
        if not settled:
            # After a stop the portal may forget the server, so no command may still be adding it to the cluster.
            print(f'{node}: a join may still be running, so the server stays in joining. The next run goes on.')
            return 1
        try:
            play(site, 'stop', server, pc_reason=reason)
        except (RuntimeError, OSError):
            print(f'{node}: stop not accepted; check the server state in the console.')
        return 1
    print(f'{node}: open and in servers.yml.')
    return 0


def main(site):
    try:
        with (site / 'generated/servers.lock').open('a') as lock:
            try:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                return 0
            return run(site)
    except (RuntimeError, OSError) as exc:
        print(exc if isinstance(exc, RuntimeError) else 'Check the site directory and generated installer files.')
        return 1


if __name__ == '__main__':
    sys.exit(main(Path(sys.argv[1]).resolve()))
