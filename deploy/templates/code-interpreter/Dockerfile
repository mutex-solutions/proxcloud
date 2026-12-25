# code-interpreter-v1 — what the e2b-code-interpreter SDKs start: a Jupyter server (Unix socket)
# behind E2B's FastAPI server on :49999, with Python, JavaScript and Bash kernels. Built like
# e2b-dev/code-interpreter template/template.py with is_docker=True (Apache-2.0; its files come
# from the pinned "upstream" build context). R and Java kernels are left out (size, start time).
# BASE_IMAGE=a CUDA PyTorch image builds code-interpreter-gpu.
ARG BASE_IMAGE=docker.io/library/python@sha256:bcaf104ef2827b827bdd0b8b351742783fc050296e1dc150113e6ec869e652d0
FROM ${BASE_IMAGE}
ENV PIP_DEFAULT_TIMEOUT=100 \
    NODE_OPTIONS=--use-openssl-ca \
    PIP_DISABLE_PIP_VERSION_CHECK=1 \
    PIP_NO_CACHE_DIR=1 \
    DEBIAN_FRONTEND=noninteractive
USER root
WORKDIR /root
# Node 22 remains maintained LTS and matches zeromq 5's C++17 binding.
# Its old exact NAN pin also needs the scoped override in kernel-package.json.
RUN apt-get update && apt-get upgrade -y \
 && apt-get install -y --no-install-recommends \
      build-essential curl git util-linux jq sudo fonts-noto-cjk ca-certificates gnupg \
 && curl -fsSL https://deb.nodesource.com/setup_22.x | bash - \
 && apt-get install -y --no-install-recommends nodejs \
 && npm install -g npm@11.21.2 \
 && rm -rf /var/lib/apt/lists/* \
 && echo 'export NODE_OPTIONS="--use-openssl-ca${NODE_OPTIONS:+ $NODE_OPTIONS}"' > /etc/profile.d/node-ca.sh
# npm 11.21.2 bundles tar 7.5.22 (CVE-2026-140229 and twenty more advisories, fixed only in tar 8), and no npm
# release bundles tar 8 yet: put tar 8.1.3 (pinned sha512) into npm and port npm's tar calls to it. Remove when
# an npm release bundles tar >= 8.0.2 (#611; common/npm-tar8/npm-tar8.sh). The kit stays in the image as a record.
COPY common/npm-tar8/ /opt/proxcloud-npm-tar8/
RUN /opt/proxcloud-npm-tar8/npm-tar8.sh && /opt/proxcloud-npm-tar8/smoke.sh
# pip 26.3 vendors a part of setuptools 70.3.0 (CVE-2025-47273), and no pip release vendors a fixed one yet: the
# script puts that part of setuptools 81.0.0 there. It says when to remove it, and stays in the image as a record.
COPY common/pip-vendored-setuptools.py /opt/proxcloud-pip/
RUN python -m pip install --upgrade pip==26.3 \
 && python /opt/proxcloud-pip/pip-vendored-setuptools.py
COPY --from=upstream template/charts charts
COPY --from=upstream template/requirements.txt requirements.txt
RUN pip install --no-cache-dir -r requirements.txt \
 && ipython kernel install --name python3 --user
COPY code-interpreter/kernel-package.json /opt/proxcloud-kernel/package.json
ENV PATH="/opt/proxcloud-kernel/node_modules/.bin:${PATH}"
RUN npm install --prefix /opt/proxcloud-kernel --omit=dev --no-audit --no-fund \
 && ijsinstall --install=global \
 && pip install --no-cache-dir bash_kernel && python -m bash_kernel.install
COPY --from=upstream template/server .server
RUN python -m venv .server/.venv \
 && .server/.venv/bin/python -m pip install --upgrade pip==26.3 \
 && .server/.venv/bin/python /opt/proxcloud-pip/pip-vendored-setuptools.py \
 && .server/.venv/bin/pip install --no-cache-dir -r .server/requirements.txt
COPY --from=upstream template/matplotlibrc .config/matplotlib/.matplotlibrc
COPY --from=upstream template/jupyter-healthcheck.sh template/start-up.sh template/jupyter_server_config.py .jupyter/
COPY --from=upstream template/ipython_kernel_config.py .ipython/profile_default/
COPY --from=upstream template/startup_scripts .ipython/profile_default/startup
RUN chmod +x .jupyter/jupyter-healthcheck.sh .jupyter/start-up.sh
# Exercise all installed kernels (including Node 22), not just package metadata.
COPY code-interpreter/smoke-kernels.py /tmp/proxcloud-smoke-kernels.py
RUN timeout --kill-after=5s 85s python /tmp/proxcloud-smoke-kernels.py && rm /tmp/proxcloud-smoke-kernels.py
COPY common/setup-user.sh /usr/local/sbin/proxcloud-setup-user
RUN proxcloud-setup-user
WORKDIR /home/user
