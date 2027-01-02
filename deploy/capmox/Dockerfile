# proxcloud-capmox: the Cluster API provider for Proxmox (ionos-cloud/cluster-api-provider-proxmox) v0.9.2, built from
# the upstream source of its release tag with go-proxmox v0.12.0 (upstream pull request #978, two commits), a check
# of the VM's identity before it is deleted, another try for a clone that found its storage locked, a disk that an earlier clone
# left there or its VM number taken, an end for the deletion of a machine whose VM number went to a VM that the cluster's
# token cannot read, cards of a Proxmox PCI mapping for a machine that asks for them, and the delete of a VM that moved to
# another Proxmox node.
# Built, scanned, published and attested only by .github/workflows/capmox.yml, on a proxcloud-capmox-v* tag.
#
# Why: the v0.9.2 release links go-proxmox v0.8.2, whose Cluster.CheckID reads a taken VM ID only from the message
# "VM <id> already exists". pve-manager 9.2.30 and later answer "guest ID <id> is already in use", which v0.8.2 returns
# as an error, so the provider never deletes a ProxmoxMachine there. go-proxmox v0.12.0 reads both messages. No upstream
# release carries it yet. The provider version stays v0.9.2 (the BOM's capi.*.infrastructure, the clusterctl inventory);
# only the image differs, and its version says so: v0.9.2-pc.N, N counted from 1 for each published build.
#
# patches/, each checked against the sha256 written here before it is applied:
#   capmox-v0.9.2-go-proxmox-v0.12.0.patch  upstream #978 as `git format-patch` wrote it, byte for byte (the file
#                                           github.com/ionos-cloud/cluster-api-provider-proxmox/pull/978.patch).
#                                           go.mod, go.sum, the adapter's deprecated Node constructor (NodeRef) and
#                                           the tests of the two packages.
#   capmox-v0.9.2-modules.patch             go.mod and go.sum only: golang.org/x/net and x/text at the versions of the
#                                           clusterctl image (X_NET, X_TEXT) and what they force. No Go source.
#   capmox-v0.9.2-delete-identity.patch     ours, from v0.9.2-pc.2: vmservice.DeleteVM, the client's DeleteVM (with its
#                                           interface and mock) and their tests. v0.9.2 deletes by VM ID alone and
#                                           repeats it until the VM is gone, so an ID that Proxmox gave to another VM
#                                           meanwhile destroyed that VM. The patch compares the SMBIOS UUID (or the
#                                           name) first and again on the last read before the delete, sends no delete
#                                           while Proxmox runs a task on the VM, and never deletes VM 9999, whose
#                                           number the CSI disks carry. The cases are in the head of the patch.
#   capmox-v0.9.2-clone-retry.patch         ours, from v0.9.2-pc.3: taskservice's look at a failed task, vmservice's
#                                           ReconcileVM and DeleteVM, MachineScope.HasFailed and their tests. Proxmox
#                                           ends a clone that waits 10 seconds for the lock of its storage, which
#                                           several clones at once on a shared storage reach, and v0.9.2 gives such a
#                                           machine up for good. The patch gives up only the VM ID, deletes nothing and
#                                           clones again a minute later, ten times at most. Every other failed task is
#                                           final (clone-left-disk takes two out of that), and a VM without a name is
#                                           never deleted as the machine's. Why that is safe is in the head of the patch,
#                                           which is all that changed in it for pc.4.
#   capmox-v0.9.2-delete-outside-pool.patch ours, from v0.9.2-pc.4: vmservice.DeleteVM, the client's PoolHasVM (with
#                                           its interface and mock) and their tests. A machine whose VM was destroyed by
#                                           somebody else stayed Deleting for ever when its VM ID went to a VM outside
#                                           the pool that the cluster's token has rights on: every read is a 403. The
#                                           patch asks the machine's own pool: when that answers and does not list the
#                                           ID, the machine is finished and no VM is touched. The cases are in the head
#                                           of the patch.
#   capmox-v0.9.2-clone-left-disk.patch     ours, from v0.9.2-pc.4: taskservice's look at a failed clone, vmservice's
#                                           record of a machine's clones and choice of the next VM ID, the client's CloneVM,
#                                           two functions of MachineScope, the updates that the machine controller looks at,
#                                           and their tests. A clone that found its storage locked can leave its cloud-init
#                                           drive, whose name is made of the VM ID alone, and the next machine with that ID was
#                                           given up for good: "already exists". The patch
#                                           clones such a machine again a second later, and one whose ID another VM got at the
#                                           same moment, counted with the clones that found the storage locked. No clone goes
#                                           back to a VM ID that this machine has failed with, or takes 9999. The ID is stored
#                                           before Proxmox is asked, so that a lost write makes no second clone, and that write
#                                           alone brings no look: a clone that Proxmox refuses is asked for less and less often,
#                                           as in v0.9.2. It deletes nothing. The texts of each storage are in the head of the
#                                           patch.
#   capmox-v0.9.2-hostpci.patch             ours, from v0.9.2-pc.5: vmservice's configuration and start of a VM, a new file
#                                           hostpci.go, the client's DeleteVM and their tests. The API has no field for PCI
#                                           devices, so the annotation vm.proxcloud.io/hostpci: "MAPPING:COUNT" of a machine names
#                                           its cards. The cluster chart writes it from 0.3.3 on (machineGPUs of a node group).
#                                           The VM gets machine=q35 and one hostpciN for each card before its first start, and
#                                           Proxmox picks a free card at every start. Without one the start fails and is asked for
#                                           again. The provider starts no such VM without its cards, and takes neither one that
#                                           somebody else started without them nor another VM that got the ID and the name of the
#                                           machine's. A machine without the annotation is treated as before. The delete now also
#                                           stops a VM that is paused or that KVM halted, whatever the machine:
#                                           Proxmox destroyed none of these, and its cards stayed taken. The cases are in the head
#                                           of the patch.
#   capmox-v0.9.2-local-control-plane.patch source for pc.6: a kubeadm control plane may name three local templates.
#                                           The provider reserves a distinct host per machine of the same template
#                                           generation and clones only on that host. No cross-node clone or migration.
#   capmox-v0.9.2-delete-moved.patch        ours, from v0.9.2-pc.7: vmservice.DeleteVM and its tests. A VM that changed its
#                                           Proxmox node while its Machine was being deleted counted as gone, because the old
#                                           node answers "does not exist", and kept running without a Machine. The patch asks
#                                           the cluster which node has the VM ID and deletes the machine's own VM there. The
#                                           cases are in the head of the patch.
# -mod=readonly makes the build fail instead of editing go.mod or go.sum, so every module download is verified against
# the go.sum lines of upstream and of the patches. GitHub generates the source archive on request (the release has no
# source asset): if its bytes ever change, the build fails on the sha256 and the pin is recomputed from the tag's
# commit, 0691ffd179cef609cad6f26fc3beed82927f30a3 (git get-tar-commit-id prints it). A new upstream version or a new
# patch means new checksums, a new image version below and a new tag.

# golang:1.26.12-bookworm, multi-platform index digest: the builder of deploy/clusterctl/Dockerfile (a test keeps them
# equal). v0.9.2's go.mod asks for Go 1.26.10 and upstream builds with golang:1.26; GOTOOLCHAIN=local keeps go from
# fetching another.
FROM golang@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff AS build
ENV CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOTOOLCHAIN=local GOWORK=off GOFLAGS="-mod=readonly -trimpath" \
    GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org GONOSUMDB= GONOPROXY= GOPRIVATE= GOINSECURE= \
    GO_PROXMOX=v0.12.0 X_NET=v0.64.0 X_TEXT=v0.44.0

ADD --checksum=sha256:2cd6493a1f5c4eb17c50b203546bde60e72e3ecc6790697a1cbfeec4dccab006 \
    https://github.com/ionos-cloud/cluster-api-provider-proxmox/archive/refs/tags/v0.9.2.tar.gz /src/capmox.tar.gz
COPY patches/capmox-v0.9.2-go-proxmox-v0.12.0.patch patches/capmox-v0.9.2-modules.patch patches/capmox-v0.9.2-delete-identity.patch patches/capmox-v0.9.2-clone-retry.patch patches/capmox-v0.9.2-delete-outside-pool.patch patches/capmox-v0.9.2-clone-left-disk.patch patches/capmox-v0.9.2-hostpci.patch patches/capmox-v0.9.2-local-control-plane.patch patches/capmox-v0.9.2-delete-moved.patch /src/
# The package and the flags are upstream's (Dockerfile of the tag: go build -o manager cmd/main.go, no -X); the tests
# are those of the packages the patches touch, the upstream regression test for both messages among them. Of the controller's
# only ours run: upstream's need an API server.
RUN set -eu; cd /src; \
    echo "a6cfa3380cfc3e8af74580383eed68608b82b6f8b9a28c7ddfbb3af209e79b7d  capmox-v0.9.2-go-proxmox-v0.12.0.patch" | sha256sum -c -; \
    echo "17f5629c256ccdc4e6154c7091a3bd012082c415c69e05a06b1be1304a319f8d  capmox-v0.9.2-modules.patch" | sha256sum -c -; \
    echo "b06890527a2d480419b4798336f684ae984eef4df3e39ede1d944b1402a654c6  capmox-v0.9.2-delete-identity.patch" | sha256sum -c -; \
    echo "71309ffc338b0725f7b27d68a216a051dbe52402c8fc511d2902a47e924c7208  capmox-v0.9.2-clone-retry.patch" | sha256sum -c -; \
    echo "22e197e5a657bc9ccbe49e7e136eb58fdf379a20ab63034fc9767e6d4aa5d8e1  capmox-v0.9.2-delete-outside-pool.patch" | sha256sum -c -; \
    echo "814f3658bf42267e3fb4e5a4f200283cb0dea91876beaf4da92765ef5a3ec166  capmox-v0.9.2-clone-left-disk.patch" | sha256sum -c -; \
    echo "278b7a27d6728a8b80f3377e467ab4f719b687751f5c93f10273218322f26988  capmox-v0.9.2-hostpci.patch" | sha256sum -c -; \
    echo "ec350b331263abbbfac6ca846d6a92209c3c3b76fe623079446e80909edc15c8  capmox-v0.9.2-local-control-plane.patch" | sha256sum -c -; \
    echo "2cf9fba9d4d293bef1592faea49aef5a16108460028a9bb214968bcac7e6807c  capmox-v0.9.2-delete-moved.patch" | sha256sum -c -; \
    mkdir capmox; cd capmox; tar -xzf ../capmox.tar.gz --strip-components=1; \
    git apply ../capmox-v0.9.2-go-proxmox-v0.12.0.patch; git apply ../capmox-v0.9.2-modules.patch; \
    git apply ../capmox-v0.9.2-delete-identity.patch; git apply ../capmox-v0.9.2-clone-retry.patch; \
    git apply ../capmox-v0.9.2-delete-outside-pool.patch; git apply ../capmox-v0.9.2-clone-left-disk.patch; \
    git apply ../capmox-v0.9.2-hostpci.patch; \
    git apply ../capmox-v0.9.2-local-control-plane.patch; git apply ../capmox-v0.9.2-delete-moved.patch; \
    go test ./pkg/cloudinit/...; \
    go test ./internal/inject/... ./internal/service/... ./pkg/proxmox/... ./pkg/scope/...; \
    go test -run '^(TestRefusedClone_IsAskedForLessAndLess|TestMoreThanClonesChanged)$' ./internal/controller; \
    go build -o /out/manager -ldflags "-s -w" ./cmd/main.go; \
    go version -m /out/manager > /out/manager.modules; \
    grep -q "github.com/luthermonson/go-proxmox[[:space:]]$GO_PROXMOX[[:space:]]" /out/manager.modules; \
    grep -q "golang.org/x/net[[:space:]]$X_NET[[:space:]]" /out/manager.modules; \
    grep -q "golang.org/x/text[[:space:]]$X_TEXT[[:space:]]" /out/manager.modules
# Build-time proof that the binary starts with no network at all. The final image has no shell to run it in.
RUN --network=none /out/manager --help 2>&1 | grep -q -- --leader-elect

# gcr.io/distroless/static:nonroot, multi-platform index digest: the base of the upstream image, so the provider's
# Deployment (runAsNonRoot, no shell needed) runs it unchanged. A new base is a new image version below.
FROM gcr.io/distroless/static@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/manager /manager
USER 65532:65532
ENTRYPOINT ["/manager"]

ARG REVISION=unknown
LABEL org.opencontainers.image.source="https://github.com/mutex-solutions/proxcloud" \
      org.opencontainers.image.description="ProxCloud CAPMOX: cluster-api-provider-proxmox v0.9.2 built from source with go-proxmox v0.12.0 (upstream pull request 978), deletes only the machine's own VM, clones again when the storage was locked or has a disk that an earlier clone left or the VM number was taken, ends a deletion whose VM is no longer in the machine's pool, attaches cards of a PCI mapping, deletes a VM that moved on its new node" \
      org.opencontainers.image.version="v0.9.2-pc.7" \
      org.opencontainers.image.revision="$REVISION"
