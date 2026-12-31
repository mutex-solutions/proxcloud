#!/bin/sh
# Installed only in the managed one-job image. The generic distro SSH/cloud-init contract is not runner authority.
set -eu
test -x /opt/actions-runner/bin/Runner.Listener
test -d /opt/hostedtoolcache/go
test ! -e /opt/actions-runner/.runner
test ! -e /opt/actions-runner/.credentials
git --version >/dev/null
docker buildx version >/dev/null
docker compose version >/dev/null
[ "$(wc -l < /proc/swaps)" -eq 1 ]
systemctl mask ssh.service ssh.socket apt-daily.timer apt-daily-upgrade.timer snapd.socket snapd.service
# Packer still uses SSH during assembly. Both activation paths are masked in the resulting guest.
install -d /usr/local/libexec /etc/docker /etc/buildkit /etc/cloud/cloud.cfg.d
printf '%s\n' '{"registry-mirrors":["https://mirror.gcr.io"]}' > /etc/docker/daemon.json
printf '%s\n' '[registry."docker.io"]' '  mirrors = ["mirror.gcr.io"]' > /etc/buildkit/buildkitd.toml
# docker buildx create --driver docker-container reads this default configuration for the runner user (root).
install -d -m 0755 /etc/pc-runner/buildx
install -m 0644 /etc/buildkit/buildkitd.toml /etc/pc-runner/buildx/buildkitd.default.toml
cat > /etc/cloud/cloud.cfg.d/95-pc-runner.cfg <<'EOF'
ssh_pwauth: false
disable_root: true
package_update: false
package_upgrade: false
swap:
  size: 0
bootcmd:
  - [/usr/local/libexec/pc-runner-boot]
EOF
cat > /usr/local/libexec/pc-runner-boot <<'EOF'
#!/bin/sh
set -eu
# Missing or malformed serial: no path watcher, no guest work. An operator can still smoke a plain full clone.
serial=$(cat /sys/class/dmi/id/product_serial)
case "$serial" in pc-runner-life-*) minutes=${serial#pc-runner-life-} ;; *) exit 0 ;; esac
case "$minutes" in ''|0*|*[!0-9]*|??????*) exit 1 ;; esac
# Pool's maximum job time plus idle/grace/contingency (5 days + 330 minutes).
[ "$minutes" -le 7530 ]
[ "$(findmnt -n -o FSTYPE --target /run)" = tmpfs ]
[ "$(wc -l < /proc/swaps)" -eq 1 ]
install -d -m 0700 /run/pc-runner
# OnBootSec counts from VM boot, not from cloud-init completion. Failure leaves the path unit disabled.
systemd-run --quiet --on-boot="${minutes}min" --timer-property=AccuracySec=1s --unit=pc-runner-deadline /usr/bin/systemctl poweroff
systemctl is-active --quiet pc-runner-deadline.timer
systemctl start --no-block pc-runner.path
EOF
cat > /etc/systemd/system/pc-runner.path <<'EOF'
[Unit]
Description=Watch for one runner credential in volatile memory
Requires=pc-runner-deadline.timer
After=pc-runner-deadline.timer
[Path]
PathChanged=/run/pc-runner/jit
Unit=pc-runner.service
EOF
cat > /etc/systemd/system/pc-runner.service <<'EOF'
[Unit]
Description=Run exactly one GitHub Actions JIT job
Requires=pc-runner-deadline.timer
After=cloud-final.service docker.service pc-runner-deadline.timer
ConditionPathExists=!/run/pc-runner/spent
[Service]
Type=oneshot
WorkingDirectory=/opt/actions-runner
UMask=0077
Environment=RUNNER_ALLOW_RUNASROOT=1
Environment=RUNNER_TOOL_CACHE=/opt/hostedtoolcache
Environment=AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache
Environment=BUILDX_CONFIG=/etc/pc-runner/buildx
ExecStart=/usr/local/libexec/pc-runner-launch
ExecStopPost=/usr/bin/systemctl --no-block poweroff
StandardOutput=null
StandardError=null
Restart=no
EOF
cat > /usr/local/libexec/pc-runner-launch <<'EOF'
#!/bin/sh
set -eu
cd /run/pc-runner
# A single handoff per boot. Never log, parse as shell, put in user-data, or restart on failure.
# The writer renames the complete file to this name: what is here is never half written.
mkdir spent
[ -f jit ] && [ ! -L jit ] && [ "$(wc -c < jit)" -le 45000 ]
config=$(cat jit)
rm -f jit
test -n "$config"
if [ "$config" = pc-smoke-only-v1 ]; then
  # Non-secret smoke canary; no registration with GitHub. An unread file powers the VM off too, so the test looks for
  # this file first and then for the stopped VM. The time is for its next look.
  : > canary-read
  sleep 30
  exit 0
fi
cd /opt/actions-runner
exec ./run.sh --jitconfig "$config"
EOF
cat > /usr/local/libexec/pc-runner-check <<'EOF'
#!/bin/sh
set -eu
test "$(wc -l < /proc/swaps)" -eq 1
test "$(findmnt -n -o FSTYPE --target /run/pc-runner)" = tmpfs
test "$(stat -c '%a:%u' /run/pc-runner)" = 700:0
test ! -e /run/pc-runner/jit && test ! -e /run/pc-runner/spent
test ! -e /opt/actions-runner/.runner && test ! -e /opt/actions-runner/.credentials
test -x /opt/actions-runner/bin/Runner.Listener
test "$(systemctl is-enabled ssh.service || :)" = masked
test "$(systemctl is-enabled ssh.socket || :)" = masked
systemctl is-active --quiet pc-runner-deadline.timer
systemctl is-active --quiet pc-runner.path
docker buildx version >/dev/null
docker compose version >/dev/null
git --version >/dev/null
EOF
chmod 0755 /usr/local/libexec/pc-runner-boot /usr/local/libexec/pc-runner-launch /usr/local/libexec/pc-runner-check
