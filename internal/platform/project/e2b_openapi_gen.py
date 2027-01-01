"""Regenerates e2b_openapi.json: E2B's own OpenAPI document (e2b-dev/runtime spec/openapi.yml,
Apache-2.0) cut down to the operations ProxCloud serves, converted to OpenAPI 3.1, with ProxCloud's
differences added (docs/e2b-compat.md). The router parity test (e2b_openapi_test.go) fails when a
route and this document disagree.

    curl -fsSLo /tmp/e2b-openapi.yml https://raw.githubusercontent.com/e2b-dev/runtime/e85b9f5/spec/openapi.yml
    python3 -I internal/platform/project/e2b_openapi_gen.py /tmp/e2b-openapi.yml > internal/platform/project/e2b_openapi.json
"""

import copy
import json
import sys

import yaml

UPSTREAM = "e2b-dev/runtime@e85b9f5 spec/openapi.yml"

# Pause, resume and fork are refused everywhere (sandbox.SavedLifecycleAvailable). Their E2B descriptions promise a resume
# or explain how to get one, so the texts here replace them (REPLACED) instead of following them.
HELD = ("Not available now at any location: the answer is 403 and nothing changes. A running sandbox keeps running and a "
        "paused one keeps its saved state. Neither another `memory` value nor a retry helps; ask the operator of the platform.")
CONNECT = ("Returns the details of a running sandbox. Its time to live is only extended, after the usage checks of the create "
           "(409, 403, 503).\n\nProxCloud: a paused sandbox is not resumed. " + HELD)
CREATE = "ProxCloud: `secure` is ignored (envd always needs its token); `volumeMounts` → 400; `mcp` must be an object (the SDK starts the gateway). `autoPause` and `autoResume` are not available now: 403, or 400 where the location cannot take snapshots or has no wake token, for `autoResume` without `autoPause` and for `autoPauseMemory: true`. Waits for phased startup (default total/scheduling/pull/runtime 900/120/720/600 s, hard total 1800), with a first-Ready runtime TTL and one outer cancellation/deadline envelope including final access. Failure cleanup is bounded to 30 s; no expired usable success. Passes the same checks as the native create: suspended project 409, suspended billing profile 403, provider DISABLED or a release gate not holding 503, project quota 429. No request is replayed: `Idempotency-Key` is ignored and there is no `Should-Retry` header, so a create sent again after a lost answer can start, and bill, a second sandbox. List the sandboxes before you repeat it. Extensions: `gpu`, `cpuCount`, `memoryMB`."

# (method, path) -> ProxCloud difference, appended to the description. None = same as E2B.
OPS = {
    ("get", "/health"): None,
    ("post", "/sandboxes"): CREATE,
    ("post", "/v2/sandboxes"): CREATE,
    ("get", "/sandboxes"): "ProxCloud: running and paused sandboxes; everything in one page.",
    ("get", "/v2/sandboxes"): "ProxCloud: everything in one page.",
    ("post", "/sandboxes/{sandboxID}/pause"): "Pause the sandbox.\n\nProxCloud: " + HELD + " `memory: true` → 400.",
    ("post", "/sandboxes/{sandboxID}/resume"): "Resume a paused sandbox.\n\nProxCloud: " + HELD + " 409 when the sandbox is already running. The usage checks of the create (409, 403, 503) and the check of `timeout` (400) come first.",
    ("post", "/sandboxes/{sandboxID}/fork"): "Create new sandboxes from a snapshot of this one.\n\nProxCloud: " + HELD + " The checks of `count` (at most 10) and `timeout` (400) and the usage checks of the create (409, 403, 503) come first.",
    ("post", "/sandboxes/{sandboxID}/snapshots"): "ProxCloud: filesystem only, `memory: true` → 400. Changed files of more than 20 GiB unpacked → 400. Passes the usage checks of the create. Billed per GB-hour until DELETE /templates/{templateID}.",
    ("get", "/snapshots"): "ProxCloud: everything in one page.",
    ("get", "/sandboxes/metrics"): "ProxCloud: always empty.",
    ("get", "/sandboxes/{sandboxID}"): "ProxCloud: `diskSizeMB` is always 0. A sandbox that ended before its time (it wrote more than its 10 GiB of disk) answers 404 with the reason for 10 minutes.",
    ("delete", "/sandboxes/{sandboxID}"): "ProxCloud: for a retained pause, 204 follows snapshot cleanup and billing archival. If cleanup fails, 503 leaves the discard pending; repeat the same DELETE.",
    ("post", "/sandboxes/{sandboxID}/timeout"): "ProxCloud: passes the usage checks of the create (409, 403, 503).",
    ("post", "/sandboxes/{sandboxID}/refreshes"): "ProxCloud: an extension passes the usage checks of the create.",
    ("post", "/sandboxes/{sandboxID}/connect"): CONNECT,
    ("post", "/v2/sandboxes/{sandboxID}/connect"): CONNECT,
    ("put", "/sandboxes/{sandboxID}/network"): "ProxCloud: `allowOut`, `denyOut`, `dnsServers`; `allowPublicTraffic` only at create.",
    ("get", "/sandboxes/{sandboxID}/logs"): "ProxCloud: the newest 1000 lines; no `start` or `limit`.",
    ("get", "/v2/sandboxes/{sandboxID}/logs"): "ProxCloud: the newest 1000 lines; no cursor.",
    ("get", "/sandboxes/{sandboxID}/metrics"): "ProxCloud: always empty.",
    ("get", "/templates"): "ProxCloud: the project's templates, then the location's built-in ones. `lastSpawnedAt` is always null: the last use is not recorded.",
    ("get", "/templates/aliases/{alias}"): None,
    ("get", "/templates/{templateID}"): None,
    ("delete", "/templates/{templateID}"): "ProxCloud: an alias in the path removes only that alias and answers 200 with the remaining names; the ID or the primary name deletes the template (204).",
    ("get", "/templates/{templateID}/tags"): None,
    ("post", "/templates/tags"): None,
    ("delete", "/templates/tags"): None,
    ("post", "/v3/templates"): "ProxCloud: 503 where the location has no template registry or build bucket.",
    ("get", "/templates/{templateID}/files/{hash}"): "ProxCloud: the upload URL points at this API (PUT …/upload, authenticated by the token in it), up to 2 GiB.",
    ("post", "/v2/templates/{templateID}/builds/{buildID}"): "ProxCloud: steps RUN, COPY, ENV, WORKDIR, USER; `fromImageRegistry` types registry, gcp and aws (explicit caller keys exchanged for a region-matching ECR token); independent buildCpu/buildMemoryGiB/buildDiskGiB, not runtime size; stable stage-prefix paged diagnostics; no layer cache between builds; 30 min per build, provider-configured concurrency (default 2) per project; passes the usage checks of the sandbox create. WORKDIR expands build environment variables. A first relative path without variables requires a known parent template directory; otherwise the request returns 400.",
    ("get", "/templates/{templateID}/builds/{buildID}/status"): None,
}

REPLACED = {("post", "/sandboxes/{sandboxID}/" + op) for op in ("pause", "resume", "fork", "connect")} | {
    ("post", "/v2/sandboxes/{sandboxID}/connect")}

# (schema, property) -> what ProxCloud does with the field where the E2B schema says something else.
NOT_RESUMED = {"description": "ProxCloud: ignored. A paused sandbox is not resumed now, whatever the value."}
FIELDS = {
    ("NewSandbox", "timeout"): {"default": 300},
    ("ResumedSandbox", "timeout"): {"default": 300},
    ("ResumedSandbox", "memory"): NOT_RESUMED,
    ("ConnectSandbox", "memory"): NOT_RESUMED,
    ("ConnectSandboxV2", "memory"): NOT_RESUMED,
    ("SandboxPauseRequest", "memory"): {"default": False, "description": "ProxCloud: true → 400, as no memory is saved. Without it the pause answers 403: it is not available now."},
    ("SandboxPauseRequest", "requireHealthyGuest"): {"description": "ProxCloud: ignored."},
    ("SandboxSnapshotRequest", "memory"): {"default": False, "description": "ProxCloud: true → 400. A snapshot holds the filesystem only: a sandbox created from it starts without the processes, memory and open connections of the source, which keeps running."},
}
FIELDS.update({(schema, name): change for schema in ("NewSandbox", "NewSandboxV2") for name, change in {
    "autoPause": {"description": "ProxCloud: true is refused. Pause is not available now."},
    "autoPauseMemory": {"default": False, "description": "ProxCloud: true → 400, as no memory is saved."},
}.items()})

# Errors that ProxCloud answers on top of the upstream document. Every operation but /health checks the key and its
# project first (e2bAuth), so EVERY applies to all of them.
EVERY = ("401", "403", "500", "503")
ANSWERS = {
    ("post", "/sandboxes"): ("409",),
    ("post", "/sandboxes/{sandboxID}/pause"): ("400",),
    ("post", "/sandboxes/{sandboxID}/fork"): ("400",),
    ("post", "/sandboxes/{sandboxID}/snapshots"): ("409",),
    ("post", "/sandboxes/{sandboxID}/timeout"): ("400", "409"),
    ("post", "/sandboxes/{sandboxID}/refreshes"): ("400", "409"),
    ("put", "/sandboxes/{sandboxID}/network"): ("400",),
    ("get", "/templates/{templateID}"): ("404",),
    ("delete", "/templates/{templateID}"): ("404", "409"),
    ("post", "/templates/tags"): ("409",),
    ("delete", "/templates/tags"): ("409",),
    ("get", "/templates/{templateID}/files/{hash}"): ("409",),
    ("post", "/v2/templates/{templateID}/builds/{buildID}"): ("404", "409"),
}

TIMEOUT_CONFLICT = "The project is suspended or being deleted, or the sandbox is still starting or busy."
CONFLICTS = {
    "/sandboxes": "The project is suspended, or no sandbox machine has room for the requested size or GPUs. Nothing was created.",
    "/sandboxes/{sandboxID}/timeout": TIMEOUT_CONFLICT,
    "/sandboxes/{sandboxID}/refreshes": "An extension can conflict. " + TIMEOUT_CONFLICT,
    "/v2/templates/{templateID}/builds/{buildID}": (
        "The project is suspended or being deleted, the build already started, or its parent template changed before launch. "
        "If the parent changed, start a new build."),
}

GPU = {"type": "object", "description": "ProxCloud extension: whole GPUs of a model the location offers.",
       "required": ["model"], "properties": {"model": {"type": "string", "examples": ["nvidia-3090"]},
                                             "count": {"type": "integer", "minimum": 1, "default": 1}}}


def to31(node):
    """OpenAPI 3.0 -> 3.1: nullable becomes a "null" type (`example` is still valid in 3.1)."""
    if isinstance(node, dict):
        node = {k: to31(v) for k, v in node.items()}
        if node.pop("nullable", False):
            if "type" in node:
                t = node["type"]
                node["type"] = (t if isinstance(t, list) else [t]) + ["null"]
            elif "$ref" in node or "allOf" in node or "oneOf" in node or "anyOf" in node:
                node = {"anyOf": [{k: v for k, v in node.items() if k not in ("description",)}, {"type": "null"}],
                        **({"description": node["description"]} if "description" in node else {})}
        return node
    if isinstance(node, list):
        return [to31(x) for x in node]
    return node


def refs(node, out):
    if isinstance(node, dict):
        r = node.get("$ref")
        if isinstance(r, str) and r.startswith("#/components/"):
            out.add(tuple(r.split("/")[2:4]))
        for v in node.values():
            refs(v, out)
    elif isinstance(node, list):
        for v in node:
            refs(v, out)


def main():
    up = yaml.safe_load(open(sys.argv[1]))
    paths = {}
    for (m, p), note in OPS.items():
        op = copy.deepcopy(up["paths"][p][m])
        if (m, p) in REPLACED:
            op["description"] = note
        elif note:
            op["description"] = (op.get("description", "") + "\n\n" + note).strip()
        paths.setdefault(p, {})
        for k in ("parameters",):
            if k in up["paths"][p]:
                paths[p][k] = copy.deepcopy(up["paths"][p][k])
        # ProxCloud's auth: the sandbox API key in X-API-Key or as a bearer; /health is open.
        op["security"] = [] if p == "/health" else [{"ApiKeyAuth": []}, {"ApiKeyBearer": []}]
        if p == "/health":
            op["responses"] = {"200": {"description": "The service is healthy"}}
        else:
            for status in EVERY + ANSWERS.get((m, p), ()):
                op["responses"].setdefault(status, {"$ref": "#/components/responses/" + status})
        if m == "post" and p in CONFLICTS:
            op["responses"]["409"]["description"] = CONFLICTS[p]
        if (m, p) == ("post", "/v2/sandboxes"):
            # The same handler: no Idempotency-Key, no Should-Retry, and the answers of the older route.
            del op["parameters"]
            op["responses"] = copy.deepcopy(paths["/sandboxes"]["post"]["responses"])
        if (m, p) in REPLACED:
            op["responses"]["403"]["description"] = ("Pause, resume and fork are not available now: nothing was changed. "
                                                     "Also the answer when the key, the project or the billing profile may not do this.")
            for status in {"201", "204"} & set(op["responses"]):
                op["responses"][status]["description"] = "Not answered now: pause, resume and fork are not available."
        if (m, p) == ("delete", "/templates/{templateID}"):
            op["responses"]["200"] = {
                "description": "The path named an alias: only that alias was removed. Answers the names that remain.",
                "content": {"application/json": {"schema": {
                    "type": "object", "required": ["aliases"],
                    "properties": {"aliases": {"type": "array", "items": {"type": "string"}}}}}}}
        paths[p][m] = op
    comps = up.get("components", {})
    keep, todo = set(), set()
    refs(paths, todo)
    while todo:
        k = todo.pop()
        if k in keep or k[1] not in comps.get(k[0], {}):
            continue
        keep.add(k)
        refs(comps[k[0]][k[1]], todo)
    components = {"securitySchemes": {
        "ApiKeyAuth": comps["securitySchemes"]["ApiKeyAuth"],
        "ApiKeyBearer": {"type": "http", "scheme": "bearer", "description": "The same sandbox API key as a bearer token."},
    }}
    for kind, name in sorted(keep):
        components.setdefault(kind, {})[name] = comps[kind][name]
    env_vars = components.get("schemas", {}).get("EnvVars")
    if env_vars:
        env_vars["additionalProperties"]["description"] = "Sandbox environment values are literal, including dollar signs."
    # A built-in template has one build, named like the template.
    build_id = components.get("schemas", {}).get("TemplateBuild", {}).get("properties", {}).get("buildID")
    if build_id:
        build_id.pop("format", None)
    schemas = components["schemas"]
    for (schema, name), change in FIELDS.items():
        schemas[schema]["properties"][name].update(change)
    # An error is {code, message} without a semantic code, and no answer says how the guest agent was at the pause.
    del schemas["Error"]["properties"]["error_code"]
    for schema in schemas.values():
        schema.get("properties", {}).pop("envdUnresponsiveAtPause", None)
    schemas.pop("EnvdUnresponsiveAtPause", None)
    # ProxCloud create extensions.
    for nsb in (schemas["NewSandbox"], schemas["NewSandboxV2"]):
        nsb.setdefault("properties", {}).update({
            "gpu": GPU,
            "cpuCount": {"type": "integer", "minimum": 1, "description": "ProxCloud extension: vCPUs within the location's limit."},
            "memoryMB": {"type": "integer", "minimum": 1, "description": "ProxCloud extension: memory, rounded up to whole GiB."},
        })
    doc = {
        "openapi": "3.1.0",
        "info": {
            "title": "ProxCloud E2B-compatible API",
            "version": "1",
            "description": "The E2B API as ProxCloud serves it, for the stock E2B SDKs and CLI. Generated from "
                           + UPSTREAM + " (Copyright E2B, Apache License 2.0), cut down to the operations ProxCloud "
                           "serves; ProxCloud's differences are noted per operation and in the docs (E2B API page).",
            "license": {"name": "Apache-2.0", "identifier": "Apache-2.0"},
        },
        "servers": [{"url": "https://api.{domain}/e2b", "variables": {"domain": {"default": "example.org",
                                                                            "description": "the portal's API host"}}}],
        "paths": paths,
        "components": components,
    }
    json.dump(to31(doc), sys.stdout, indent=1, sort_keys=True)
    print()


main()
