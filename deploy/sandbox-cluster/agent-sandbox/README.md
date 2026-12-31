# agent-sandbox (vendored)

`sandbox-with-extensions.yaml` is the release asset of
[kubernetes-sigs/agent-sandbox](https://github.com/kubernetes-sigs/agent-sandbox) **v1.0.13**, unchanged below a
three-line header: the `Sandbox` CRD (`agents.x-k8s.io`), the extension CRDs (`extensions.agents.x-k8s.io`) and the
controller in `agent-sandbox-system`.

- Upstream: `https://github.com/kubernetes-sigs/agent-sandbox/releases/download/v1.0.13/sandbox-with-extensions.yaml`
- sha256 of the upstream file (this file without its first three lines):
  `3d474efa7e5b5dae38e912d72ee1da9168ca5accf4c4dd3b029de320c48d7a25`
- Licence: Apache License 2.0, copyright The Kubernetes Authors; the text is in `LICENSE` next to this file.

Check: `tail -n +4 sandbox-with-extensions.yaml | sha256sum`.

Upgrade: download the new release asset, put the header back on top with the new version and checksum, update this
file, and run the sandbox drill again (docs/managed-sandbox.md). Apply it with `kubectl apply --server-side`: the
CRDs are too large for the client-side `last-applied-configuration` annotation.

The file contains the full Kubernetes pod template schema, which names in-tree volume plugins of other platforms;
that is why this directory is excluded from the repository's previous-backend term gate.
