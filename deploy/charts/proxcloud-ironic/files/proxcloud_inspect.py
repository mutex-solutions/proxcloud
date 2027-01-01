"""Inspection of a server that is not proven to be the right one: it is started only from off, and never switched off or
restarted before the agent on it has answered. Everything else is the agent inspection of the engine.

start.py makes this module known to the conductor as the inspect interface proxcloud-off-only.
"""
from ironic.common import exception
from ironic.common import states
from ironic.common import utils
from ironic.conductor import utils as conductor
from ironic.drivers import redfish
from ironic.drivers.modules import inspect_utils
from ironic.drivers.modules.inspector import AgentInspect


class OnlyOn:
    """The power interface of a node without the requests that end what runs on it."""

    def __init__(self, power):
        self._power = power

    def __getattr__(self, name):
        return getattr(self._power, name)

    def set_power_state(self, task, power_state, timeout=None):
        if power_state != states.POWER_ON:
            raise exception.PowerStateFailure(pstate=power_state)
        return self._power.set_power_state(task, power_state, timeout=timeout)

    def reboot(self, task, timeout=None):
        raise exception.PowerStateFailure(pstate=states.REBOOT)


def protect(task):
    """Holds until the engine lets go of the node, so also for its clean-up after an error."""
    if not isinstance(task.driver.power, OnlyOn):
        task.driver.power = OnlyOn(task.driver.power)


def is_off(task):
    return task.driver.power.get_power_state(task) == states.POWER_OFF  # asks the BMC


def require_off(task):
    if not is_off(task):
        raise exception.HardwareInspectionFailure(error='the server is not off, so it was left alone')


class OffOnlyInspect(AgentInspect):

    def inspect_hardware(self, task):
        protect(task)
        require_off(task)
        return super().inspect_hardware(task)

    def _power_on_or_reboot(self, task):
        require_off(task)  # the preparation of the boot medium takes a while
        conductor.node_power_action(task, states.POWER_ON)

    def abort(self, task):
        """Also the end of an inspection that failed or took too long. A server that is on stays on."""
        protect(task)
        if is_off(task):
            return super().abort(task)
        inspect_utils.clear_lookup_addresses(task.node)
        utils.pop_node_nested_field(task.node, 'driver_internal_info', 'inspector_manage_boot')
        task.node.save()
        # The engine's own clean-up begins with a power-off. Without the medium the next start is from the disk again.
        task.driver.boot._eject_all(task)


# The engine takes an interface only from the list of the hardware type.
_supported = redfish.RedfishHardware.supported_inspect_interfaces.fget
redfish.RedfishHardware.supported_inspect_interfaces = property(lambda self: _supported(self) + [OffOnlyInspect])
