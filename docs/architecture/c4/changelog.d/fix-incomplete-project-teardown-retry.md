## 2026-12-31: Persist incomplete project teardown retries

**What changed:** The deletion sweep stores the retry time and backoff step on the project document. Any replica can resume the teardown under the existing sweep lease, without running final billing again. A clean teardown with a failed document removal still retries just the removal. Resources with no safe deletion path stay on record for the operator. A retryable managed Kubernetes deletion blocks teardown of the Proxmox pool and network even before Kubernetes reports a pending release.
