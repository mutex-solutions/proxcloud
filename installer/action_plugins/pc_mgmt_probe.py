"""Read local k3s state and bound the guest clock offset over the SSH connection."""
import time

from ansible.plugins.action import ActionBase


class ActionModule(ActionBase):
    def run(self, tmp=None, task_vars=None):
        result = super().run(tmp, task_vars)
        state = self._low_level_execute_command(
            "if k3s kubectl --request-timeout=3s get --raw /readyz >/dev/null 2>&1; then echo ready; "
            "elif [ -d /var/lib/rancher/k3s/server/db/etcd/member ]; then echo member; "
            "elif [ -e /etc/systemd/system/k3s.service ] || [ -d /var/lib/rancher/k3s/server ]; "
            "then echo configured; else echo fresh; fi"
        )
        if state['rc'] != 0 or state['stdout'].strip() not in ('ready', 'member', 'configured', 'fresh'):
            return dict(result, failed=True, msg='Could not inspect local k3s state')
        result['state'] = state['stdout'].strip()
        sync = self._low_level_execute_command('timedatectl show -p NTPSynchronized --value')
        if sync['rc'] == 0 and sync['stdout'].strip() in ('yes', 'no'):
            result['synced'] = sync['stdout'].strip() == 'yes'
        intervals = []
        for _ in range(3):
            start = time.time_ns()
            sample = self._low_level_execute_command('date +%s%N')
            end = time.time_ns()
            if sample['rc'] == 0 and sample['stdout'].strip().isdigit() and end >= start:
                remote = int(sample['stdout'].strip())
                intervals.append((remote - end, remote - start))
        if intervals:
            result['clock'] = min(intervals, key=lambda bound: bound[1] - bound[0])
        return result
