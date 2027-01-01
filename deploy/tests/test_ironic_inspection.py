"""The inspect interface proxcloud-off-only in the pinned engine image, with the engine's own inspection, Redfish driver and
database code against a small BMC. Needs Docker. The container has no network."""
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import threading
import unittest


# What becomes of the node, the power, the resets that its BMC got, and whether the medium is still in the drive.
CASES = {
    # The reason for the interface: the engine's own one ends what runs on the machine.
    'engine interface, server on': ('inspect wait', 'On', ['ForceOff', 'On'], True),
    'server off': ('inspect wait', 'On', ['On'], True),
    'server on': ('inspect failed', 'On', [], False),
    'server started while the medium goes in': ('inspect failed', 'On', [], False),
    'abort': ('inspect failed', 'On', ['On'], False),
    'timeout': ('inspect failed', 'On', ['On'], False),
    'agent answered': ('manageable', 'Off', ['On', 'ForceOff'], False),
}


class InspectionTest(unittest.TestCase):
    def test_in_engine_image(self):
        root = Path(__file__).resolve().parents[2]
        image = re.search(r'quay\.io/metal3-io/ironic@sha256:[0-9a-f]{64}', (root / 'deploy/compose/compose.ironic.yaml').read_text()).group()
        subprocess.run(['docker', 'pull', '-q', image], check=True, stdout=subprocess.DEVNULL, timeout=300)

        def run(name):
            return subprocess.run(
                ['docker', 'run', '--rm', '--network', 'none', '--read-only', '--tmpfs', '/tmp:mode=1777', '--user', '997:994',
                 '-v', f'{root}/deploy/charts/proxcloud-ironic/files:/package:ro', '-v', f'{Path(__file__).resolve()}:/check.py:ro',
                 '--entrypoint', '/usr/bin/python3.12', image, '-B', '/check.py', 'start', name], capture_output=True, text=True, timeout=300)

        with ThreadPoolExecutor(len(CASES)) as pool:
            for name, done in zip(CASES, pool.map(run, CASES)):
                with self.subTest(name):
                    self.assertEqual(0, done.returncode, done.stdout[-4000:] + done.stderr[-8000:])
                    self.assertEqual(CASES[name], tuple(json.loads(done.stdout.splitlines()[-1])))


def start():
    """As for the conductor: start.py registers the interface for the process that follows."""
    sys.path.insert(0, '/package')
    import start as package
    package.add_interfaces()
    os.execv(sys.executable, [sys.executable, '-B', '-u', __file__, 'case', sys.argv[2]])


class BMC:
    """One Redfish system with one virtual CD drive."""

    def __init__(self):
        from http.server import BaseHTTPRequestHandler
        from socketserver import ThreadingTCPServer  # an HTTPServer asks the DNS for its own name
        self.power, self.resets, self.media, self.boot = 'Off', [], None, 'Disabled'
        self.after_insert = lambda: None
        bmc, system, manager = self, '/redfish/v1/Systems/1', '/redfish/v1/Managers/1'
        drive = manager + '/VirtualMedia/Cd'

        def link(path):
            return {'@odata.id': path}

        def members(path, member):
            return {'@odata.id': path, 'Name': 'c', 'Members': [link(member)], 'Members@odata.count': 1}

        def action(path, name):
            return {name: {'target': path + '/Actions/' + name.lstrip('#')}}

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def answer(self, status, body=None):
                data = json.dumps(body).encode() if body is not None else b''
                self.send_response(status)
                self.send_header('Content-Type', 'application/json')
                self.send_header('Content-Length', str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def do_GET(self):
                path = self.path.rstrip('/')
                found = {
                    '/redfish/v1': {'@odata.id': '/redfish/v1', 'Id': 'r', 'Name': 'r', 'RedfishVersion': '1.6.0', 'UUID': 'u',
                                    'Systems': link('/redfish/v1/Systems'), 'Managers': link('/redfish/v1/Managers')},
                    '/redfish/v1/Systems': members(path, system),
                    '/redfish/v1/Managers': members(path, manager),
                    system: {'@odata.id': system, 'Id': '1', 'Name': 's', 'PowerState': bmc.power, 'Manufacturer': 'Test',
                             'Boot': {'BootSourceOverrideTarget': 'Cd' if bmc.boot != 'Disabled' else 'None',
                                      'BootSourceOverrideEnabled': bmc.boot, 'BootSourceOverrideMode': 'UEFI',
                                      'BootSourceOverrideTarget@Redfish.AllowableValues': ['None', 'Cd', 'Hdd', 'Pxe']},
                             'Links': {'ManagedBy': [link(manager)]}, 'Actions': action(system, '#ComputerSystem.Reset')},
                    manager: {'@odata.id': manager, 'Id': '1', 'Name': 'm', 'ManagerType': 'BMC',
                              'VirtualMedia': link(manager + '/VirtualMedia'), 'Links': {'ManagerForServers': [link(system)]}},
                    manager + '/VirtualMedia': members(path, drive),
                    drive: {'@odata.id': drive, 'Id': 'Cd', 'Name': 'd', 'MediaTypes': ['CD', 'DVD'], 'Inserted': bmc.media is not None,
                            'Image': bmc.media, 'ConnectedVia': 'URI', 'WriteProtected': True,
                            'Actions': action(drive, '#VirtualMedia.InsertMedia') | action(drive, '#VirtualMedia.EjectMedia')},
                }.get(path)
                self.answer(200 if found else 404, found or {})

            def body(self):
                return json.loads(self.rfile.read(int(self.headers.get('Content-Length') or 0)) or b'{}')

            def do_PATCH(self):
                bmc.boot = self.body().get('Boot', {}).get('BootSourceOverrideEnabled', bmc.boot)
                self.answer(204)

            def do_POST(self):
                body = self.body()
                if self.path.endswith('ComputerSystem.Reset'):
                    bmc.resets.append(body['ResetType'])
                    bmc.power = 'Off' if body['ResetType'] in ('ForceOff', 'GracefulShutdown') else 'On'
                elif self.path.endswith('InsertMedia'):
                    bmc.media = body['Image']
                    bmc.after_insert()
                elif self.path.endswith('EjectMedia'):
                    bmc.media = None
                self.answer(204)

        server = ThreadingTCPServer(('127.0.0.1', 0), Handler)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.url = f'http://127.0.0.1:{server.server_address[1]}'

    def turn_on(self):
        self.power = 'On'


def case():
    from unittest import mock
    import ironic.command  # noqa: F401  prepares threads and texts, as in the conductor
    from ironic.common import context, driver_factory, exception, service, states
    from ironic.conf import CONF
    service.prepare_service('ironic', ['ironic', '--config-file', '/package/common.conf', '--config-file', '/package/conductor.conf'])
    CONF.set_override('connection', 'sqlite:////tmp/check.db', 'database')
    CONF.set_override('tempdir', '/tmp')
    CONF.set_override('endpoint_override', 'https://agent.invalid', 'service_catalog')
    from ironic import objects
    from ironic.conductor import inspection, task_manager
    from ironic.conductor import utils as conductor
    from ironic.db import migration
    from ironic.drivers.modules import image_utils, inspect_utils
    migration.create_schema()
    objects.register_all()
    admin = context.get_admin_context()

    def inspect(node):
        with task_manager.acquire(admin, node.id, shared=False) as task:
            try:
                inspection.inspect_hardware(task)
            except exception.HardwareInspectionFailure as e:
                print('   refused:', e)

    def aborted(node):
        inspect(node)
        with task_manager.acquire(admin, node.id, shared=False) as task:
            inspection.abort_inspection(task)

    def timed_out(node):
        inspect(node)
        with task_manager.acquire(admin, node.id, shared=False) as task:
            task.process_event('fail')
            conductor.cleanup_inspectwait_timeout(task)

    def answered(node):
        inspect(node)
        with task_manager.acquire(admin, node.id, shared=False) as task:
            task.process_event('resume')
            with mock.patch.object(inspect_utils, 'run_inspection_hooks'), mock.patch.object(inspect_utils, 'store_inspection_data'), \
                    mock.patch.object(conductor, 'node_cache_firmware_components'):
                inspection.continue_inspection(task, {}, {})

    name = sys.argv[2]
    bmc = BMC()
    if name.endswith('server on'):
        bmc.turn_on()
    elif 'started while' in name:
        bmc.after_insert = bmc.turn_on
    node = objects.Node(admin, uuid='00000000-0000-4000-8000-000000000001', driver='redfish',
                        inspect_interface='agent' if name.startswith('engine') else 'proxcloud-off-only',
                        provision_state=states.INSPECTING, target_provision_state=states.MANAGEABLE, power_state=states.POWER_OFF,
                        driver_info={'redfish_address': bmc.url, 'redfish_system_id': '/redfish/v1/Systems/1', 'redfish_username': 'u',
                                     'redfish_password': 'p', 'redfish_verify_ca': False, 'redfish_auth_type': 'basic'},
                        properties={'capabilities': 'boot_mode:uefi'})
    driver_factory.check_and_update_node_interfaces(node)
    node.create()
    with mock.patch.object(image_utils, 'prepare_deploy_iso', return_value='http://media.invalid/agent.iso'), \
            mock.patch.object(image_utils, 'cleanup_iso_image'), mock.patch.object(inspect_utils, 'create_ports_if_not_exist'):
        {'abort': aborted, 'timeout': timed_out, 'agent answered': answered}.get(name, inspect)(node)
    node.refresh()
    print(json.dumps([node.provision_state, bmc.power, bmc.resets, bmc.media is not None]))


if __name__ == '__main__':
    if sys.argv[1:2] in (['start'], ['case']):
        globals()[sys.argv[1]]()
    else:
        unittest.main()
