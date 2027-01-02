## 2026-12-31: Function builds end on a lost machine and on their disk limit

**What changed:** The function build worker closes an attempt without a result 35 minutes after its dispatch also when the cluster still answers, and then deletes its pod by UID although it has not ended. Time that this last read proves is still charged. A running container extends the charge only within those 35 minutes, while its node is `Ready` and its pod is neither being deleted nor reported as lost. An eviction for a disk limit of the pod itself ends the build; one for a machine that ran short is still tried again. Project steps that read a GitHub App registration take a shared row lock instead of an exclusive one.

**Why:** Only the kubelet of a machine can end its pods, so the attempt of a lost machine held its location for ever. A project that waited for its cluster held the registration row that all projects read.

**Diagrams updated:** none. This is the behaviour of the existing function build worker.
