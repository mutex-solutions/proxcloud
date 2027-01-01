"""Check the portal settings that stage 40 hands to the chart: ISO staging, Vault continuity and portal_values."""
from collections.abc import Mapping
import posixpath
import re

# The chart values that portal_values may set, with the keys of those that are settings of their own. The installer writes
# none of them itself, so nothing here can replace what it decides (images, URLs, replicas, database, realms).
PORTAL_VALUES = {
    "api": {
        "extraEnv": None, "extraVolumes": None, "extraVolumeMounts": None,
        "metrics": ("enabled", "port", "existingSecret", "tlsSecret", "from", "serviceMonitor", "prometheusRule"),
        "tracing": ("endpoint", "headersSecret", "caSecret", "sampler", "samplerArg"),
        "projectMetrics": ("enabled",),
        "vaultNative": ("enabled", "existingSecret", "allowedSources", "loadBalancerIP", "oidcSecret", "oidcCASecret"),
    },
    "keycloakConfigCli": {"vault": ("hosts", "existingSecret")},
}
_NAME = re.compile(r"[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?")
_ENV = re.compile(r"[A-Za-z_][A-Za-z0-9_]*")
_SECRET_ENV = re.compile(r"(PASSWORD|PASSWD|SECRET|TOKEN|(DEFAULT|ACCESS|PRIVATE|API)_KEY|OTEL_EXPORTER_OTLP_(TRACES_)?HEADERS)$")
_LOGIN_IN_URL = re.compile(r"://[^/@\s]*:[^/@\s]+@")
# The chart's own rules (templates/api/vault-native.yaml, keycloak/config-cli.yaml): what it refuses to render must stop
# here, before Argo CD keeps the old release without a word.
_SECRET_NAME = re.compile(r"(?=.{1,253}$)[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*")
_OCTET = r"(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9][0-9]?|0)"
_IPV4 = rf"(?!(0|127|169\.254|22[4-9]|2[3-5][0-9])\.){_OCTET}(\.{_OCTET}){{3}}"
_VAULT_HOST = re.compile(r"(?=.{1,253}$)([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)+[a-z]([-a-z0-9]{0,61}[a-z0-9])?")
# The API variables the chart writes for every installer site. extraEnv is appended to them: a name there twice is refused
# by the cluster, or takes the place of what the installer decided.
_INSTALLER_ENV = re.compile(
    r"PROXCLOUD_(SELF_(API_|UI_|ADMIN_)?BASE_URL|DB_(READ_)?URL|ENCRYPTION_DEFAULT_KEY|UPDATE_CHECK|INSTALL_METHOD|BILLING_PROVIDER"
    r"|SSO_(KC_CLIENT_SECRET|KC_MANAGE_MAIL|RESERVED_DOMAINS)|JOBS_(WORKER_CONCURRENCY|POLL_INTERVAL|LEASE_DURATION)"
    r"|SERVER_SHUTDOWN_(DELAY|GRACE))"
    r"|AUTH_(MAIN|ADMIN|ADMIN_API)_OAUTH2_(ISSUER_URI|CLIENT_ID|DISCOVERY_URI)")


def _chart_env(config):
    """Matches the variables that the chart writes for these settings."""
    # The shape of portal_values is not checked yet: a wrong one is for _values_problem to name.
    jobs, api = config["jobs"], config["portal_values"].get("api")
    settings = {k: v for k, v in api.items() if isinstance(v, Mapping)} if isinstance(api, Mapping) else {}
    metrics, tracing = settings.get("metrics", {}), settings.get("tracing", {})
    more = [name for name, on in (
        ("PROXCLOUD_JOBS_SCHEDULER_ENABLED", jobs["scheduler_enabled"]),
        ("PROXCLOUD_JOBS_MAINTENANCE_ENABLED", str(jobs["maintenance_enabled"]).lower() == "false"),
        ("PROXCLOUD_JOBS_DEBUG_TRIGGERS", jobs["debug_triggers"]),
        ("PROXCLOUD_CERTIFICATES_LETSENCRYPT", str(config["certificates"]["letsencrypt"]).lower() == "true"),
        ("PROXCLOUD_UPLOAD_(DIR|RESUMABLE)", config["customer_iso"]["staging_claim"]),
        ("PROXCLOUD_(CSI_GATEWAY_(ADDR|TLS_CERT|TLS_KEY|URL|CA_FILE)|LB_CONTROLLER_IMAGE)", config["mode"] == "split"),
        ("PROXCLOUD_VAULT_CONTINUITY_.*", config["vault_continuity"]["host_path"]),
        ("PROXCLOUD_VAULT_(NATIVE|OIDC)_.*", settings.get("vaultNative", {}).get("enabled")),
        ("PROXCLOUD_METRICS_(ADDR|TOKEN)", metrics.get("enabled")),
        ("PROXCLOUD_METRICS_TLS_(CERT|KEY)", metrics.get("enabled") and metrics.get("tlsSecret")),
        ("PROXCLOUD_PROJECT_METRICS_ENABLED", settings.get("projectMetrics", {}).get("enabled")),
        ("OTEL_EXPORTER_OTLP_ENDPOINT", tracing.get("endpoint")),
        ("OTEL_EXPORTER_OTLP_HEADERS", tracing.get("headersSecret")),
        ("OTEL_EXPORTER_OTLP_CERTIFICATE", tracing.get("caSecret")),
        ("OTEL_TRACES_SAMPLER", tracing.get("endpoint") and tracing.get("sampler")),
        ("OTEL_TRACES_SAMPLER_ARG", tracing.get("endpoint") and tracing.get("samplerArg") not in (None, "")),
    ) if on]
    return re.compile("|".join([_INSTALLER_ENV.pattern, *more]))


def _text(value):
    return value if isinstance(value, str) else ""


def _rows(value):
    return isinstance(value, (list, tuple)) and all(isinstance(row, Mapping) and _text(row.get("name")) for row in value)


def _env_problem(rows, taken):
    if not _rows(rows):
        return "must be a list of {name, value} or {name, valueFrom}"
    seen = set()
    for row in rows:
        name = row["name"]
        if not _ENV.fullmatch(name) or name in seen:
            return f"{name} is not a variable name, or is there twice"
        seen.add(name)
        if taken.fullmatch(name):
            return f"{name} is set by the installer or the chart: remove it from extraEnv"
        if set(row) == {"name", "valueFrom"} and isinstance(row["valueFrom"], Mapping):
            continue
        if set(row) != {"name", "value"} or not isinstance(row["value"], str):
            return f"{name} needs either value, a quoted string, or valueFrom"
        if row["value"] and (_SECRET_ENV.search(name) or _LOGIN_IN_URL.search(row["value"])):
            return f"{name} holds a secret: put it in a Secret and use valueFrom.secretKeyRef"
    return ""


def _vault_problem(values, keycloak):
    api = values.get("api", {})
    native = api.get("vaultNative", {})
    if "enabled" in native and not isinstance(native["enabled"], bool):
        return ".api.vaultNative.enabled must be a YAML boolean"
    if native.get("enabled"):
        secret = _text(native.get("existingSecret"))
        if not _SECRET_NAME.fullmatch(secret) or secret in ("proxcloud-secrets", "proxcloud-csi-gateway-tls"):
            return ".api.vaultNative.existingSecret must name a Secret made for the Vault listener"
        sources = native.get("allowedSources")
        if (not isinstance(sources, (list, tuple)) or not 1 <= len(sources) <= 32
                or not all(re.fullmatch(_IPV4 + "/32", _text(source)) for source in sources)
                or len(set(sources)) != len(sources)):
            return ".api.vaultNative.allowedSources must list 1 to 32 different edge IPv4 addresses, each as a /32"
        address = native.get("loadBalancerIP", "")
        if not isinstance(address, str) or (address and not re.fullmatch(_IPV4, address)):
            return ".api.vaultNative.loadBalancerIP must be a usable IPv4 address of its own"
        if native.get("oidcCASecret") and not native.get("oidcSecret"):
            return ".api.vaultNative.oidcCASecret needs oidcSecret"
        if any(volume["name"] == "vault-native-tls" for volume in api.get("extraVolumes", [])):
            return ".api.extraVolumes: the name vault-native-tls is the chart's"
        for mount in api.get("extraVolumeMounts", []):
            path, own = posixpath.normpath(mount["mountPath"]) + "/", "/etc/proxcloud/vault-native/"
            if mount["name"] == "vault-native-tls" or path.startswith(own) or own.startswith(path):
                return ".api.extraVolumeMounts must not cover the Vault listener's TLS files"
        if not any(row["name"] == "PROXCLOUD_PLATFORM_ENABLED" and row.get("value", "").lower() == "true"
                   for row in api.get("extraEnv", [])):
            return '.api.vaultNative needs PROXCLOUD_PLATFORM_ENABLED with value: "true" in api.extraEnv'
    vault = values.get("keycloakConfigCli", {}).get("vault", {})
    hosts = vault.get("hosts")
    if hosts:
        if not isinstance(hosts, (list, tuple)) or not all(_VAULT_HOST.fullmatch(_text(host)) for host in hosts):
            return ".keycloakConfigCli.vault.hosts must list Vault DNS names in lower case"
        if not vault.get("existingSecret"):
            return ".keycloakConfigCli.vault.hosts needs existingSecret"
        if keycloak["main_realm"] in ("master", keycloak["admin_realm"]):
            return ".keycloakConfigCli.vault needs keycloak.main_realm to be a realm of its own"
    return ""


def _values_problem(values, taken):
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
    metrics, tracing = api.get("metrics", {}), api.get("tracing", {})
    if metrics.get("enabled") and not metrics.get("existingSecret"):
        return ".api.metrics.existingSecret must name a Secret with key token"
    if tracing.get("endpoint"):
        if not re.fullmatch(r"https?://[^/@?#\s]+(/[^?#\s]*)?", _text(tracing["endpoint"])):
            return ".api.tracing.endpoint must be an HTTP or HTTPS URL without credentials, query or fragment"
    elif tracing.get("headersSecret") or tracing.get("caSecret"):
        return ".api.tracing.endpoint is required with a tracing Secret"
    problem = _env_problem(api.get("extraEnv", []), taken)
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
    problem = (_values_problem(values, _chart_env(config) if isinstance(values, Mapping) else None)
               or _vault_problem(values, config["keycloak"]))
    if problem:
        return "portal_values" + (problem if problem.startswith(".") else " " + problem)
    # Charts before v0.20.0 do not know these values and would ignore them without a word.
    newer = (iso["staging_claim"] or any(vault.values()) or values.get("keycloakConfigCli", {}).get("vault")
             or any(values.get("api", {}).get(k) for k in ("vaultNative", "metrics", "tracing", "projectMetrics")))
    version = re.match(r"v?(\d+)\.(\d+)\.", str(release))
    if newer and not config["images"]["build"] and (not version or tuple(map(int, version.groups())) < (0, 20)):
        return "ISO staging, Vault and monitoring values need the portal v0.20.0 or later, or images.build: true"
    return ""


def portal_application_problem(app):
    """Why Argo CD has not applied the portal's Application as it is now, or "". Ask for a refresh before reading it."""
    if "argocd.argoproj.io/refresh" in app.get("metadata", {}).get("annotations", {}):
        return "Argo CD has not compared it since this run changed it"
    status = app.get("status", {})
    conditions = status.get("conditions", [])
    said = "; ".join(c.get("message", "") for c in conditions if c.get("type", "").endswith("Error"))
    if any(c.get("type") in ("ComparisonError", "InvalidSpecError") for c in conditions):
        return "Argo CD cannot render it: " + said
    # Only the API's Deployment: another object may read OutOfSync for ever without harm.
    if not any(r.get("kind") == "Deployment" and r.get("name") == "proxcloud-api" and r.get("status") == "Synced"
               for r in status.get("resources", [])):
        said = said or status.get("operationState", {}).get("message", "")
        return "Argo CD has not applied the Deployment proxcloud-api" + (": " + said if said else "")
    return ""


class FilterModule:
    def filters(self):
        return {"pc_portal_settings_problem": portal_settings_problem,
                "pc_portal_application_problem": portal_application_problem}
