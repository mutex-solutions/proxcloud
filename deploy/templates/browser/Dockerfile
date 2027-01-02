# browser — Playwright 1.64 (Python package and Node, with Chromium, Firefox and WebKit) for
# headless browsing agents. Chromium runs inside the gVisor sandbox already, so launch it with
# --no-sandbox (chromium.launch(args=["--no-sandbox"])).
FROM mcr.microsoft.com/playwright/python@sha256:7d030ac0638b279ecc72493f8b6706fecef80a893679a23b02f912905c4915c0
USER root
# setuptools 84.2.1 vendors wheel 0.46.3 and jaraco.context 6.1.0 (it ships no pkg_resources; Ubuntu's
# python3-pkg-resources still provides one). virtualenv 21.15.6 bundles pip 26.3 and setuptools 84.2.1.
# /root/.cache/virtualenv is the upstream image's virtualenv seed cache, not installed software: it holds
# an unpacked pip 26.2.1 whose vendored SBOM lists old certifi/msgpack/urllib3/setuptools. virtualenv
# rebuilds it on demand from its bundled wheels, so drop it rather than ship the stale copy.
# pip 26.3 vendors a part of setuptools 70.3.0 (CVE-2025-47273), and no pip release vendors a fixed one yet: the
# script puts that part of setuptools 81.0.0 there. It says when to remove it, and stays in the image as a record.
# The upstream image is built with its apt sources pointed at azure.archive.ubuntu.com and keeps them. That
# name resolves to one address, and apt does not connect again to an address that timed out, so its own
# retries cannot help there. archive.ubuntu.com is the same archive behind many addresses, which apt tries in turn.
COPY common/pip-vendored-setuptools.py /opt/proxcloud-pip/
RUN sed -i 's|//azure\.archive\.ubuntu\.com/|//archive.ubuntu.com/|' /etc/apt/sources.list.d/ubuntu.sources \
 && apt-get update && apt-get upgrade -y \
 && apt-get install -y --no-install-recommends sudo python3-pip \
 && rm -rf /var/lib/apt/lists/* \
 && pip install --no-cache-dir --break-system-packages playwright==1.64.1 \
 && python3 -m pip install --no-cache-dir --break-system-packages --upgrade \
      certifi==2026.10.23 filelock==4.2.12 msgpack==1.2.3 setuptools==84.2.1 \
      urllib3==2.8.0 virtualenv==21.15.6 pip==26.3 \
 && python3 /opt/proxcloud-pip/pip-vendored-setuptools.py \
 && rm -rf /root/.cache/virtualenv
COPY common/setup-user.sh /usr/local/sbin/proxcloud-setup-user
RUN proxcloud-setup-user
WORKDIR /home/user
