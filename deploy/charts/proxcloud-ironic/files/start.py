"""Assemble private oslo config in tmpfs and exec stock Metal3 binaries."""
import hashlib
import os
from pathlib import Path
import re
import socket
import sys
import tempfile
import time
from urllib.parse import quote, urlsplit


def secret(path):
    value = Path('/run/ironic', path).read_text().rstrip('\r\n')
    if not value or any(ord(char) < 32 for char in value):
        raise ValueError('invalid secret file: ' + path)
    return value


def present(path):
    if not Path('/run/ironic', path).stat().st_size:
        raise ValueError('empty required file: ' + path)


def origin(name):
    value = os.environ[name]
    parsed = urlsplit(value)
    if (parsed.scheme != 'https' or not parsed.hostname or parsed.username
            or parsed.password or parsed.path or parsed.query or parsed.fragment
            or not re.fullmatch(r'https://[a-zA-Z0-9.-]+(:[0-9]{1,5})?', value)
            or parsed.port == 0):
        raise ValueError(name + ' must be a private HTTPS origin')
    return value


def check_media():
    for ext, env in (('kernel', 'IPA_KERNEL_SHA256'), ('initramfs', 'IPA_RAMDISK_SHA256')):
        with Path('/artifacts/ipa', 'ironic-python-agent.' + ext).open('rb') as artifact:
            if hashlib.file_digest(artifact, 'sha256').hexdigest() != os.environ[env]:
                raise ValueError('IPA checksum mismatch: ' + ext)


def add_interfaces():
    """Registers proxcloud_inspect.py with the engine, which finds its interfaces by the metadata of installed packages."""
    site = Path(tempfile.mkdtemp(prefix='interfaces-', dir='/tmp'))
    info = site / 'proxcloud_inspect-1.dist-info'
    info.mkdir()
    (info / 'METADATA').write_text('Metadata-Version: 2.1\nName: proxcloud-inspect\nVersion: 1\n')
    (info / 'entry_points.txt').write_text(
        '[ironic.hardware.interfaces.inspect]\nproxcloud-off-only = proxcloud_inspect:OffOnlyInspect\n')
    os.environ['PYTHONPATH'] = f'{site}:{Path(__file__).resolve().parent}'


def main(role):
    db = os.environ['DB_HOST']
    if not re.fullmatch(r'[a-z0-9][a-z0-9.-]*', db):
        raise ValueError('invalid DB_HOST')
    db_password = quote(secret('db/password'), safe='')
    with tempfile.NamedTemporaryFile(mode='w', prefix='ironic-', suffix='.conf', dir='/tmp', delete=False) as config:
        config.write(f'[database]\nconnection = mysql+pymysql://ironic:{db_password}@{db}/ironic?charset=utf8mb4\n')
        if role != 'schema':
            for path in ('tls/tls.crt', 'tls/tls.key', 'rpc/htpasswd'):
                present(path)
            config.write('\n[json_rpc]\n')
            # These ASCII tokens cannot introduce oslo interpolation or INI directives.
            for key in ('username', 'password'):
                value = secret('rpc/' + key)
                if not re.fullmatch(r'[A-Za-z0-9_-]+', value):
                    raise ValueError('RPC credentials must use ASCII URL-safe tokens')
                config.write(f'{key} = {value}\n')

    flags = ['--config-file', '/package/common.conf', '--config-file', config.name]
    if role == 'schema':
        # Only migration retries the socket, never the migration itself.
        for attempt in range(120):
            try:
                with socket.create_connection((db, 3306), timeout=2):
                    break
            except OSError:
                if attempt == 119:
                    raise ValueError('database not reachable') from None
                time.sleep(1)
        binary = '/usr/bin/ironic-dbsync'
        flags += ['upgrade']
    elif role == 'conductor':
        for path in ('bmc-ca/ca.crt', 'tls/ca.crt'):
            present(path)
        check_media()
        add_interfaces()
        for folder in ('tmp', 'state', 'state/agent-certs', 'html'):
            Path('/shared', folder).mkdir(exist_ok=True)
        os.environ['OS_DEFAULT__HOST'] = os.environ['CONDUCTOR_HOST']
        os.environ['OS_JSON_RPC__HOST_IP'] = os.environ['RPC_BIND']
        os.environ['OS_API__PUBLIC_ENDPOINT'] = origin('AGENT_URL')
        os.environ['OS_DEPLOY__EXTERNAL_CALLBACK_URL'] = origin('AGENT_URL')
        os.environ['OS_SERVICE_CATALOG__ENDPOINT_OVERRIDE'] = origin('AGENT_URL')
        os.environ['OS_DEPLOY__EXTERNAL_HTTP_URL'] = origin('BMC_MEDIA_URL')
        os.environ['OS_DEPLOY__HTTP_URL'] = origin('INSTALL_MEDIA_URL')
        flags += ['--config-file', '/package/conductor.conf']
        binary = '/usr/bin/ironic'
    elif role == 'portal':
        present('portal/htpasswd')
        present('rpc-ca/ca.crt')
        os.environ['OS_API__PUBLIC_ENDPOINT'] = origin('PORTAL_URL')
        flags += ['--config-file', '/package/portal.conf']
        binary = '/usr/bin/ironic-api'
    else:
        raise ValueError('unknown Ironic role')
    if role != 'schema':
        os.environ['OS_API__HOST_IP'] = os.environ['API_BIND']
    os.execv(binary, [binary, *flags])


if __name__ == '__main__':
    try:
        main(sys.argv[1])
    except (KeyError, OSError, ValueError):
        # Do not print exception data or an INI/URL containing credentials.
        sys.exit('Ironic startup checks failed; verify required mounts, HTTPS origins, IPA hashes and MariaDB reachability.')
