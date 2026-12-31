"""Check the portal settings that stage 40 hands to the chart: ISO staging, Vault continuity and portal_values."""
from collections.abc import Mapping
import posixpath
import re

# The chart values that portal_values may set, with the keys of those that are settings of their own. The installer writes
# none of them itself, so nothing here can replace what it decides (images, URLs, replicas, database, realms).
PORTAL_VALUES = {
    "api": {
        "extraEnv": None, "extraVolumes": None, "extraVolumeMounts": None,
        "vaultNative": ("enabled", "existingSecret", "allowedSources", "loadBalancerIP", "oidcSecret", "oidcCASecret"),
    },
    "keycloakConfigCli": {"vault": ("hosts", "existingSecret")},
}
_NAME = re.compile(r"[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?")
_ENV = re.compile(r"[A-Za-z_][A-Za-z0-9_]*")
_SECRET_ENV = re.compile(r"(PASSWORD|PASSWD|SECRET|TOKEN|(DEFAULT|ACCESS|PRIVATE|API)_KEY)$")
_LOGIN_IN_URL = re.compile(r"://[^/@\s]*:[^/@\s]+@")


def _text(value):
    return value if isinstance(value, str) else ""


def _rows(value):
    return isinstance(value, (list, tuple)) and all(isinstance(row, Mapping) and _text(row.get("name")) for row in value)


def _env_problem(rows):
    if not _rows(rows):
        return "must be a list of {name, value} or {name, valueFrom}"
    seen = set()
    for row in rows:
        name = row["name"]
        if not _ENV.fullmatch(name) or name in seen:
            return f"{name} is not a variable name, or is there twice"
        seen.add(name)
        if set(row) == {"name", "valueFrom"} and isinstance(row["valueFrom"], Mapping):
            continue
        if set(row) != {"name", "value"} or not isinstance(row["value"], str):
            return f"{name} needs either value, a quoted string, or valueFrom"
        if row["value"] and (_SECRET_ENV.search(name) or _LOGIN_IN_URL.search(row["value"])):
            return f"{name} holds a secret: put it in a Secret and use valueFrom.secretKeyRef"
    return ""


def _values_problem(values):
    if not isinstance(values, Mapping):
        return "must be a mapping of chart values"
    allowed = ", ".join(f"{section}.{key}" for section, keys in PORTAL_VALUES.items() for key in keys)
    for section, given in values.items():
        if section not in PORTAL_VALUES or not isinstance(given, Mapping) or set(given) - set(PORTAL_VALUES[section]):
            return f".{section} has a value that cannot be set here: allowed are {allowed}"
        for key, value in given.items():
            fields = PORTAL_VALUES[section][key]
            if fields is None:
                continue
            if not isinstance(value, Mapping) or set(value) - set(fields):
                return f".{section}.{key} must be a mapping of {', '.join(fields)}"
            for field in fields:
                if field.endswith("Secret") and value.get(field) and not _NAME.fullmatch(_text(value[field])):
                    return f".{section}.{key}.{field} must be the name of an existing Secret"
    api = values.get("api", {})
    problem = _env_problem(api.get("extraEnv", []))
    if problem:
        return ".api.extraEnv: " + problem
    volumes, mounts = api.get("extraVolumes", []), api.get("extraVolumeMounts", [])
    if not _rows(volumes) or len({v["name"] for v in volumes}) != len(volumes):
        return ".api.extraVolumes must be a list of volumes, each with a name of its own"
    if not _rows(mounts) or any(not _text(m.get("mountPath")).startswith("/") for m in mounts):
        return ".api.extraVolumeMounts must be a list of {name, mountPath}"
    missing = sorted({m["name"] for m in mounts} - {v["name"] for v in volumes})
    if missing:
        return f".api.extraVolumeMounts names {missing[0]}, which is not in extraVolumes"
    return ""


def portal_settings_problem(config, release=""):
    """Why stage 40 cannot hand these settings to the portal chart, or "". Never repeats a value: it may be a secret."""
    iso, vault, values = config["customer_iso"], config["vault_continuity"], config["portal_values"]
    replicated = str(config["mgmt"].get("ha", "off")).lower() in ("on", "true")
    if iso["staging_claim"]:
        path = _text(iso["staging_sub_path"])
        if not _NAME.fullmatch(_text(iso["staging_claim"])):
            return "customer_iso.staging_claim must be the name of a PersistentVolumeClaim"
        if not path or path.startswith("/") or posixpath.normpath(path) != path or path.split("/")[0] in ("..", "."):
            return "customer_iso.staging_sub_path must be a relative directory of the volume"
        if not isinstance(iso["staging_shared"], bool):
            return "customer_iso.staging_shared must be a YAML boolean"
        if replicated and not iso["staging_shared"]:
            return "customer_iso.staging_claim with mgmt.ha on needs an RWX volume and staging_shared: true"
    if any(vault.values()):
        path = _text(vault["host_path"])
        if not path.startswith("/") or path.startswith("//") or path == "/" or posixpath.normpath(path) != path:
            return "vault_continuity.host_path must be the absolute mount point of the independent disk"
        if not re.fullmatch(r"[0-9a-f]{64}", _text(vault["domain"])):
            return "vault_continuity.domain must be the recorded ID of 64 lowercase hex characters, quoted"
        if not _NAME.fullmatch(_text(vault["node"])):
            return "vault_continuity.node must be the management node with the disk, as `k3s kubectl get nodes` names it"
        if replicated:
            return "vault_continuity needs a single API: it does not work with mgmt.ha on"
    problem = _values_problem(values)
    if problem:
        return "portal_values" + (problem if problem.startswith(".") else " " + problem)
    # Charts before v0.20.0 do not know these values and would ignore them without a word.
    newer = (iso["staging_claim"] or any(vault.values()) or values.get("api", {}).get("vaultNative")
             or values.get("keycloakConfigCli", {}).get("vault"))
    version = re.match(r"v?(\d+)\.(\d+)\.", str(release))
    if newer and not config["images"]["build"] and (not version or tuple(map(int, version.groups())) < (0, 20)):
        return "customer_iso.staging_claim, vault_continuity and the Vault values need the portal v0.20.0 or later, or images.build: true"
    return ""


class FilterModule:
    def filters(self):
        return {"pc_portal_settings_problem": portal_settings_problem}
