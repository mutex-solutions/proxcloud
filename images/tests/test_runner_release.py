"""Private runner release contract, synthetic bytes only. No CLI publisher or image tool is executed."""
import copy
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
import contextlib
import io

from images import runner_profile as p, runner_release as r, vm_artifact as vm


class PrivateRelease(unittest.TestCase):
    def setUp(self):
        tmp=tempfile.TemporaryDirectory();self.addCleanup(tmp.cleanup);self.root=Path(tmp.name)
        self.stage=self.root/"stage";self.stage.mkdir();self.layout=self.root/"layout"
        self.inputs=vm.encode({"schema":1,"slug":p.SLUG,"reviewed":{"go":"1.2.3","runner":"2.3.4","go_sha256":"a"*64,"runner_sha256":"b"*64,"ubuntu_sha256":"c"*64,"images":["docker.io/library/example@sha256:"+"d"*64]}})
        disk=b"inert test bytes, not a VM image"; (self.stage/"disk.qcow2").write_bytes(disk)
        q=dict(kind="vm-template",os=p.SLUG,arch="amd64",variant="os",source_commit="a"*40,upstream_checksum="c"*64,build_version="20261229010000")
        m=dict(q,schema_version=1,image_tag=vm.image_tag(q),disk=dict(filename="disk.qcow2",format="qcow2",sha256=vm.sha(disk),bytes=len(disk),virtual_size_bytes=20<<30),clean_export_receipt=dict(kind="CleanExportReceipt",source_identity="sha256:"+"e"*64,source_commit=q["source_commit"],run_ref=r.REPO+"/actions/runs/1",request_sha256=vm.sha(vm.encode(q)),disk_sha256=vm.sha(disk),disk_bytes=len(disk),virtual_size_bytes=20<<30,checks={k:True for k in vm.CHECKS}))
        raw=vm.encode(m);(self.stage/"manifest.json").write_bytes(raw);(self.stage/"SHA256SUMS").write_bytes(vm.sums(m,raw))

    def inputs_and_artifact(self):
        pin=r.pack(self.stage,self.layout,self.inputs); raw=(self.layout/"blobs"/"sha256"/pin["oci_digest"][7:]).read_bytes();return pin,raw

    def evidence(self,pin):
        checks={"schema":1,"package_receipt":pin,"store_types":["lvmthin","zfspool"],"checks":{k:True for k in r.CHECKS},"evidence_sha256":"f"*64}
        repo="https://github.com/fixture-owner/private-fixture";wf=".github/workflows/build.yml"
        self.policy=vm.encode({"repository":repo,"repository_id":"22","owner_id":"99","workflow":wf,"runner_environment":"github-hosted","trusted_root_sha256":vm.sha(b"fixture root")})
        run=repo+"/actions/runs/2/attempts/1"; commit="b"*40; identity=repo+"/"+wf+"@refs/heads/main"
        cert={"subjectAlternativeName":identity,"buildSignerURI":identity,"buildConfigURI":identity,"issuer":"https://token.actions.githubusercontent.com","sourceRepositoryURI":repo,"sourceRepositoryRef":"refs/heads/main","sourceRepositoryIdentifier":"22","sourceRepositoryOwnerIdentifier":"99","runnerEnvironment":"github-hosted","buildTrigger":"workflow_dispatch","sourceRepositoryDigest":commit,"runInvocationURI":run}
        statement={"_type":"https://in-toto.io/Statement/v1","subject":[{"name":r.PACKAGE,"digest":{"sha256":pin["oci_digest"][7:]}}],"predicateType":"https://slsa.dev/provenance/v1","predicate":{"buildDefinition":{"externalParameters":{"workflow":{"path":wf,"ref":"refs/heads/main","repository":repo}},"resolvedDependencies":[{"uri":"git+"+repo+"@refs/heads/main","digest":{"gitCommit":commit}},{"uri":"git+"+r.REPO+"@refs/heads/main","digest":{"gitCommit":pin["source_commit"]}}]},"runDetails":{"metadata":{"invocationId":run}}}}
        return checks,[{"verificationResult":{"statement":statement,"signature":{"certificate":cert}}}]

    def test_reproducible_layout_and_scope(self):
        pin,artifact=self.inputs_and_artifact();again=r.pack(self.stage,self.root/"second",self.inputs);self.assertEqual(again,pin)
        self.assertEqual(vm.decode(artifact)["annotations"]["io.proxcloud.runner.inputs-sha256"],vm.sha(self.inputs))
        self.assertEqual(vm.decode((self.layout/"index.json").read_bytes())["manifests"][0]["digest"],pin["oci_digest"])
        q,s=self.evidence(pin);review=self.propose(self.inputs,pin,artifact,vm.encode(q),vm.encode(s));self.assertEqual(review["reviewed"]["oci_digest"],pin["oci_digest"]);self.assertEqual(review["reviewed"]["provenance_sha256"],vm.sha(vm.encode(s)))
        with self.assertRaises(FileExistsError): r.pack(self.stage,self.layout,self.inputs)

    def propose(self,*args):
        return r.candidate(*args,self.policy,vm.sha(self.policy))

    def test_refusals(self):
        pin,artifact=self.inputs_and_artifact();q,s=self.evidence(pin)
        for edit in [lambda o:o.update(oci_digest="sha256:"+o["disk_sha256"]),lambda o:o.update(package="foreign"),lambda o:o.update(inputs_sha256="f"*64),lambda o:o.update(manifest_sha256="a"*64)]:
            other=pin.copy();edit(other)
            with self.assertRaises(ValueError):self.propose(self.inputs,other,artifact,vm.encode(q),vm.encode(s))
        for key in r.CHECKS:
            bad=copy.deepcopy(q);bad["checks"][key]=1
            with self.assertRaises(ValueError):self.propose(self.inputs,pin,artifact,vm.encode(bad),vm.encode(s))
        for k,value in [("sourceRepositoryIdentifier","1"),("buildSignerURI","another-workflow"),("runnerEnvironment","self-hosted"),("buildTrigger","pull_request"),("runInvocationURI",r.REPO+"/actions/runs/3/attempts/1")]:
            bad=copy.deepcopy(s);bad[0]["verificationResult"]["signature"]["certificate"][k]=value
            with self.assertRaises(ValueError):self.propose(self.inputs,pin,artifact,vm.encode(q),vm.encode(bad))
        with self.assertRaises(ValueError):self.propose(self.inputs+b"\n",pin,artifact,vm.encode(q),vm.encode(s))
        with self.assertRaises(ValueError):r.pack(self.stage,self.root/"no-review",vm.encode({"schema":1,"slug":p.SLUG,"reviewed":None}))
        original=self.stage/"disk.qcow2";original.rename(self.root/"foreign");original.symlink_to(self.root/"foreign")
        with self.assertRaises((ValueError,OSError)):r.pack(self.stage,self.root/"linked",self.inputs)

    def test_review_only_workflow(self):
        path=Path(__file__).resolve().parents[2]/r.WORKFLOW;text=path.read_text()
        for yes in ("workflow_dispatch:","github.run_attempt == 1","ref: ${{ github.sha }}","contents: read","persist-credentials: false", "permissions: {}"):
            self.assertIn(yes,text)
        for no in ("packages:","attestations:","id-token:","contents: write","oras ","attest-build-provenance@","pull_request:","schedule:","self-hosted","inputs.","upload-artifact@"):
            self.assertNotIn(no,text)
        self.assertIsNone(json.loads((p.INPUT_FILE.parent/"published-v1.json").read_text())["reviewed"])

    def test_local_proposal_never_writes_a_pin(self):
        pin,artifact=self.inputs_and_artifact();q,s=self.evidence(pin)
        evidence=self.root/"private";evidence.mkdir(mode=0o700);self.stage.chmod(0o700)
        pfile=self.root/"inputs-v1.json";pfile.write_bytes(self.inputs)
        (self.root/"builder-v1.json").write_bytes(vm.encode({"schema":1,"slug":p.SLUG,"reviewed":vm.sha(self.policy)}))
        smoke=b"fixture only, no real boot";q["evidence_sha256"]=vm.sha(smoke)
        files={"package-receipt.json":vm.encode(pin),"oci-manifest.json":artifact,"qualification.json":vm.encode(q),
               "smoke-evidence.json":smoke,"builder-policy.json":self.policy,"trusted-root.json":b"fixture root",
               "verified-result.json":vm.encode(s),"registry-package.json":vm.encode({"name":"proxcloud-vm-ubuntu-2404-runner","package_type":"container","visibility":"private","owner":{"id":341487370}})}
        for k,v in files.items():(evidence/k).write_bytes(v)
        def run(layout):
            out=io.StringIO()
            with patch.object(p,"INPUT_FILE",pfile),contextlib.redirect_stdout(out),contextlib.redirect_stderr(io.StringIO()):
                code=r.main(["propose","--private-evidence",str(evidence),"--readback",str(self.stage),"--layout",str(self.root/layout)])
            return code,out.getvalue()
        rc,proposal=run("proposal");self.assertEqual(rc,0);self.assertEqual(json.loads(proposal)["reviewed"]["oci_digest"],pin["oci_digest"])
        self.assertFalse((self.root/"published-v1.json").exists());self.assertNotIn("private-fixture",proposal)
        (evidence/"registry-package.json").write_bytes(files["registry-package.json"].replace(b'"private"',b'"public"'))
        self.assertEqual(run("wrong-visibility")[0],2)
        (evidence/"registry-package.json").write_bytes(files["registry-package.json"]);(evidence/"smoke-evidence.json").write_bytes(b"changed")
        self.assertEqual(run("swapped-boot-proof")[0],2)
