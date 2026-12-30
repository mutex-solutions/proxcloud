#!/usr/bin/env python3
"""Private runner release workflow. Offline, no guest execution, upload, credentials or pin mutation."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import sys

if __package__:
    from . import runner_profile as profile, vm_artifact as vm
else:
    import runner_profile as profile
    import vm_artifact as vm

PACKAGE = "ghcr.io/mutex-solutions/proxcloud-vm-ubuntu-2404-runner"
REPO = "https://github.com/mutex-solutions/proxcloud"
# Public source checks only. Never accepted as a private builder's identity.
WORKFLOW = ".github/workflows/private-runner-release.yml"
MANIFEST = "application/vnd.oci.image.manifest.v1+json"
INDEX = "application/vnd.oci.image.index.v1+json"
LAYERS = {"disk.qcow2": "application/x-qemu-disk", "manifest.json": "application/vnd.proxcloud.vm-template.manifest.v1+json", "SHA256SUMS": "text/plain"}
CHECKS = ("sanitized_export", "full_clone_boot", "root_growth", "linked_clone_no_target_store", "native_cloud_init_only",
          "no_active_swap", "guest_deadline_enforced", "one_dummy_handoff", "host_observed_shutdown", "clone_and_volumes_absent")
HEX = r"[0-9a-f]{64}"


def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def wire(value):
    return (json.dumps(value, sort_keys=True, separators=(",", ":")) + "\n").encode()


def desc(media, raw):
    return {"mediaType": media, "size": len(raw), "digest": "sha256:" + vm.sha(raw)}


def inputs_sha(raw):
    profile.inputs(raw)  # refuse unreviewed or malformed assembly inputs
    return vm.sha(raw)


def read_local(path, limit=65536):
    path = Path(path)
    fd = os.open(path.parent, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        with vm.local_file(fd, path.name, limit) as f:
            return f.read(limit+1)
    finally:
        os.close(fd)


def pack(stage, destination, input_raw):
    """Produce a content-addressed OCI image layout, never a tenant/public registry publication."""
    ins = profile.inputs(input_raw)
    root = Path(destination)
    fd = os.open(stage, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        require(set(os.listdir(fd)) == set(LAYERS), "expected exactly three sealed exporter files")
        m = vm.verify(fd)
        require(m["os"] == profile.SLUG and m["variant"] == "os" and m["upstream_checksum"] == ins["ubuntu_sha256"], "private profile or Ubuntu pin mismatch")
        # Re-read fixed names when copying, verify each output hash against the already validated contract.
        manifest_raw = vm.read_small(fd,"manifest.json")
        require(vm.decode(manifest_raw)==m,"manifest changed during verification")
        expected = {"disk.qcow2": m["disk"]["sha256"], "manifest.json":vm.sha(manifest_raw), "SHA256SUMS":vm.sha(vm.sums(m,manifest_raw))}
        root.mkdir(mode=0o700, parents=False, exist_ok=False)
        blobs=root/"blobs"/"sha256"; blobs.mkdir(parents=True,mode=0o700)
        layers=[]
        for name,media in LAYERS.items():
            h=hashlib.sha256(); n=0
            with vm.local_file(fd,name,vm.MAX_DISK_BYTES-1 if name=="disk.qcow2" else 65536) as src, (blobs/expected[name]).open("xb") as dst:
                while block:=src.read(1024*1024):
                    n+=len(block);require(n<vm.MAX_DISK_BYTES,"copied file exceeds bound");h.update(block);dst.write(block)
            require(h.hexdigest()==expected[name],"payload changed during copy")
            layers.append({"mediaType":media,"size":n,"digest":"sha256:"+expected[name],"annotations":{"org.opencontainers.image.title":name}})
        empty=b"{}"; config=desc("application/vnd.oci.empty.v1+json",empty); (blobs/vm.sha(empty)).write_bytes(empty)
        artifact=wire({"schemaVersion":2,"mediaType":MANIFEST,"artifactType":vm.ARTIFACT_TYPE,"config":config,"layers":layers,
                       "annotations":{"org.opencontainers.image.source":REPO,"org.opencontainers.image.revision":m["source_commit"],
                                      "io.proxcloud.runner.inputs-sha256":vm.sha(input_raw)}})
        top=desc(MANIFEST,artifact);(blobs/vm.sha(artifact)).write_bytes(artifact)
        top["annotations"]={"org.opencontainers.image.ref.name":m["image_tag"]}
        (root/"oci-layout").write_bytes(wire({"imageLayoutVersion":"1.0.0"}))
        # Last: a failed/incomplete layout never presents a valid index.
        (root/"index.json").write_bytes(wire({"schemaVersion":2,"mediaType":INDEX,"manifests":[top]}))
        return {"schema":1,"slug":profile.SLUG,"package":PACKAGE,"oci_digest":top["digest"],"manifest_sha256":expected["manifest.json"],
                "disk_sha256":expected["disk.qcow2"],"inputs_sha256":vm.sha(input_raw),"source_commit":m["source_commit"],
                "build_version":m["build_version"],"export_run":m["clean_export_receipt"]["run_ref"]}
    finally:
        os.close(fd)


def validate_descriptor(raw, pin):
    require(type(pin) is dict and set(pin)=={"schema","slug","package","oci_digest","manifest_sha256","disk_sha256","inputs_sha256","source_commit","build_version","export_run"},"invalid package receipt")
    require(type(pin["schema"]) is int and pin["schema"]==1 and pin["slug"]==profile.SLUG and pin["package"]==PACKAGE,"unexpected package identity")
    for k in ("manifest_sha256","disk_sha256","inputs_sha256"): require(vm.match(HEX,pin[k]),"invalid payload digest")
    require(vm.match(r"[0-9a-f]{40}",pin["source_commit"]) and vm.match(r"[0-9]{14}",pin["build_version"]) and vm.match(re.escape(REPO)+r"/actions/runs/[1-9][0-9]{0,19}",pin["export_run"]),"invalid build identity")
    require(pin["oci_digest"]=="sha256:"+vm.sha(raw),"registry manifest differs from packaged bytes")
    obj=vm.decode(raw); vm.keys(obj,{"schemaVersion","mediaType","artifactType","config","layers","annotations"})
    require(type(obj["schemaVersion"]) is int and obj["schemaVersion"]==2 and obj["mediaType"]==MANIFEST and obj["artifactType"]==vm.ARTIFACT_TYPE and obj["config"]==desc("application/vnd.oci.empty.v1+json",b"{}"),"wrong OCI type/config")
    require(obj["annotations"]=={"org.opencontainers.image.source":REPO,"org.opencontainers.image.revision":pin["source_commit"],"io.proxcloud.runner.inputs-sha256":pin["inputs_sha256"]},"wrong OCI source or inputs")
    require(type(obj["layers"]) is list and len(obj["layers"])==len(LAYERS),"wrong layer count")
    for layer,(name,media) in zip(obj["layers"],LAYERS.items()):
        vm.keys(layer,{"mediaType","digest","size","annotations"}); require(layer["annotations"]=={"org.opencontainers.image.title":name} and layer["mediaType"]==media and type(layer["size"]) is int and 0<layer["size"]<(vm.MAX_DISK_BYTES if name=="disk.qcow2" else 65537) and vm.match("sha256:"+HEX,layer["digest"]),"wrong layer descriptor")
        if name!="SHA256SUMS": require(layer["digest"]=="sha256:"+pin["disk_sha256" if name=="disk.qcow2" else "manifest_sha256"],"layer binding mismatch")


def qualified(input_raw, pin, manifest, qualification):
    validate_descriptor(manifest,pin)
    require(pin["inputs_sha256"]==inputs_sha(input_raw),"reviewed inputs changed")
    q=vm.decode(qualification)
    require(type(q) is dict and set(q)=={"schema","package_receipt","store_types","checks","evidence_sha256"} and type(q["schema"]) is int and q["schema"]==1 and q["package_receipt"]==pin,"qualification identifies another build")
    require(q["store_types"]==["lvmthin","zfspool"] and type(q["checks"]) is dict and set(q["checks"])==set(CHECKS) and all(q["checks"][k] is True for k in CHECKS) and vm.match(HEX,q["evidence_sha256"]),"missing exact two-store boot/cleanup evidence")


def builder_hash():
    doc = vm.decode(read_local(profile.INPUT_FILE.parent/"builder-v1.json",8192))
    require(set(doc)=={"schema","slug","reviewed"} and type(doc["schema"]) is int and doc["schema"]==1 and doc["slug"]==profile.SLUG and vm.match(HEX,doc["reviewed"]),"private builder has not been enrolled")
    return doc["reviewed"]


def verified_statement(raw,pin,policy_raw,policy_hash):
    """Select one exact result from trusted local `gh attestation verify --format json` output.

    The caller MUST independently verify the signature. JSON itself is not a credential.
    """
    require(vm.sha(policy_raw)==policy_hash,"private builder policy changed")
    builder=vm.decode(policy_raw);vm.keys(builder,{"repository","workflow","repository_id","owner_id","trusted_root_sha256","runner_environment"})
    repo,path=builder["repository"],builder["workflow"]
    require(vm.match(r"https://github\.com/[A-Za-z0-9_-]+/[A-Za-z0-9_.-]+",repo) and repo.lower()!=REPO.lower() and vm.match(r"\.github/workflows/[A-Za-z0-9_-]+\.ya?ml",path) and vm.match(r"[1-9][0-9]{0,19}",builder["repository_id"]) and builder["repository_id"]!="1429848902" and vm.match(r"[1-9][0-9]{0,19}",builder["owner_id"]) and vm.match(HEX,builder["trusted_root_sha256"]) and builder["runner_environment"] in ("self-hosted","github-hosted"), "invalid private builder enrollment")
    items=vm.decode(raw);require(type(items) is list and len(items)==1,"expected one verified result")
    v=items[0]["verificationResult"];c=v["signature"]["certificate"];identity=repo+"/"+path+"@refs/heads/main"
    require(all(c.get(k)==identity for k in ("subjectAlternativeName","buildSignerURI","buildConfigURI")) and c.get("issuer")=="https://token.actions.githubusercontent.com" and c.get("sourceRepositoryURI")==repo and c.get("sourceRepositoryRef")=="refs/heads/main" and c.get("sourceRepositoryIdentifier")==builder["repository_id"] and c.get("sourceRepositoryOwnerIdentifier")==builder["owner_id"] and c.get("runnerEnvironment")==builder["runner_environment"] and c.get("buildTrigger")=="workflow_dispatch", "verification result is not from the enrolled private builder")
    statement=vm.encode(v["statement"])
    s=vm.decode(statement)
    require(s.get("_type")=="https://in-toto.io/Statement/v1" and s.get("predicateType")=="https://slsa.dev/provenance/v1" and s.get("subject")==[{"name":PACKAGE,"digest":{"sha256":pin["oci_digest"][7:]}}],"unexpected attestation subject")
    workflow=s["predicate"]["buildDefinition"]["externalParameters"]["workflow"]
    require(workflow.get("repository")==repo and workflow.get("ref")=="refs/heads/main" and workflow.get("path")==path,"unexpected provenance workflow")
    # The export run in the artifact and the hosted private qualification run are distinct.
    require(vm.match(re.escape(repo)+r"/actions/runs/[1-9][0-9]{0,19}/attempts/1",s["predicate"]["runDetails"]["metadata"]["invocationId"]),"unexpected provenance run")
    deps=s["predicate"]["buildDefinition"]["resolvedDependencies"]
    require(any(d.get("uri")=="git+"+repo+"@refs/heads/main" and vm.match(r"[0-9a-f]{40}",d.get("digest",{}).get("gitCommit")) and d["digest"]["gitCommit"]==c.get("sourceRepositoryDigest") for d in deps) and any(d.get("uri")=="git+"+REPO+"@refs/heads/main" and d.get("digest",{}).get("gitCommit")==pin["source_commit"] for d in deps) and s["predicate"]["runDetails"]["metadata"]["invocationId"]==c.get("runInvocationURI"),"provenance lacks exact builder and image source commits")
    return statement


def candidate(input_raw, pin, manifest, qualification, verification,policy,policy_hash):
    """Construct a REVIEW PROPOSAL, not an attestation verifier or publication approval."""
    qualified(input_raw, pin, manifest, qualification)
    verified_statement(verification,pin,policy,policy_hash)
    result={k:v for k,v in pin.items() if k not in ("schema","slug")}
    result.update(qualification_sha256=vm.sha(qualification),provenance_sha256=vm.sha(verification),builder_sha256=policy_hash)
    return {"schema":1,"slug":profile.SLUG,"reviewed":result}


def review_files(directory):
    # Private directory outside any public checkout. Neither CI nor the API receives these files.
    d = Path(directory)
    return vm.decode(read_local(d/"package-receipt.json")), read_local(d/"oci-manifest.json"), read_local(d/"qualification.json")


def private_dir(path, new=False):
    """Keep disk bytes and raw evidence out of this checkout. Use existing 0700 roots."""
    path = Path(path)
    require(path.is_absolute() and path.resolve(strict=not new)==path and not path.is_relative_to(Path(__file__).resolve().parents[1]),
            "expected private absolute path outside the checkout")
    directory = path.parent if new else path
    require(directory.is_dir() and directory.stat().st_uid==os.geteuid() and not directory.stat().st_mode & 0o077,
            "private owner-only directory required")
    return path


def main(argv=None):
    parser=argparse.ArgumentParser(description=__doc__);sub=parser.add_subparsers(dest="cmd",required=True)
    sub.add_parser("inputs")
    p=sub.add_parser("pack");p.add_argument("--stage",required=True);p.add_argument("--layout",required=True)
    p=sub.add_parser("propose");p.add_argument("--private-evidence",required=True);p.add_argument("--readback",required=True);p.add_argument("--layout",required=True)
    args=parser.parse_args(argv)
    try:
        raw=read_local(profile.INPUT_FILE,16384);inputs_sha(raw)
        if args.cmd=="inputs":result={"inputs_sha256":vm.sha(raw),"builder_sha256":builder_hash()}
        elif args.cmd=="pack":result=pack(private_dir(args.stage),private_dir(args.layout,new=True),raw)
        else:
            policy_hash=builder_hash();d=private_dir(args.private_evidence);pin,manifest,q=review_files(d)
            require(pack(private_dir(args.readback),private_dir(args.layout,new=True),raw)==pin,"private registry readback mismatches package receipt")
            reg=vm.decode(read_local(d/"registry-package.json")); require(reg.get("name")=="proxcloud-vm-ubuntu-2404-runner" and reg.get("package_type")=="container" and reg.get("visibility")=="private" and type(reg.get("owner",{}).get("id")) is int and reg["owner"]["id"]==341487370,"private registry visibility unverified")
            policy=read_local(d/"builder-policy.json",8192);require(vm.sha(policy)==policy_hash and vm.sha(read_local(d/"trusted-root.json",256*1024))==vm.decode(policy)["trusted_root_sha256"],"untrusted verifier policy/root")
            require(vm.sha(read_local(d/"smoke-evidence.json",1024*1024))==vm.decode(q)["evidence_sha256"],"missing or changed private smoke evidence")
            result=candidate(raw,pin,manifest,q,read_local(d/"verified-result.json",256*1024),policy,policy_hash)
        print(json.dumps(result,indent=2,sort_keys=True));return 0
    except (OSError,ValueError,TypeError,KeyError,AttributeError,RecursionError):
        print("Private runner release refused: inputs are unreviewed or evidence is incomplete or inconsistent.",file=sys.stderr);return 2


if __name__=="__main__": sys.exit(main())
