# dsh — the base template plus the DeepSeek Harness (MIT), a coding agent (bring your own DeepSeek API key).
# The harness wants Node 24.22.3 or newer and the base has Node 22: this Node is for the dsh command alone, and `node`
# stays the base's for everything that runs in the sandbox.
ARG BASE
FROM docker.io/library/node:24-bookworm-slim@sha256:57701ab7c5e907b8a28c043c4ae5dad66156fc2016bc05602f07d688cf2c0202 AS node24
FROM ${BASE}
USER root
COPY --from=node24 /usr/local/bin/node /opt/dsh/node/bin/node
# npm runs on the same Node, so that a package with native code installs the build for it. A project of its own and not
# `npm install -g`, because only a project can override a dependency. package.json has three, for fixes that the
# harness's own versions lack: the MCP server library, fflate, and tar 8 in place of 7. tar 8 has no Node streams, so
# tar8.diff fits the one caller (MIT) to it; the build stops here when a new version changed that file. Remove an
# override when the harness asks for such a version itself. The sources of its Windows helpers are of no use here, and
# scanners report what they lock.
COPY dsh/package.json dsh/tar8.diff /opt/dsh/
RUN cd /opt/dsh && PATH=/opt/dsh/node/bin:$PATH npm install --omit=dev --no-audit --no-fund --no-package-lock \
 && patch -p1 --forward --no-backup-if-mismatch -d node_modules/@deepseek-ai/dsh-upstream-skills < tar8.diff \
 && rm -rf node_modules/@deepseek-ai/*/native/windows tar8.diff && npm cache clean --force
COPY --chmod=0755 dsh/dsh.sh /usr/local/bin/dsh
RUN test "$(node --version)" = v22.23.5 && test "$(HOME=/tmp/dsh-smoke dsh --version)" = 0.4.0-rc.2 && rm -rf /tmp/dsh-smoke
WORKDIR /home/user
