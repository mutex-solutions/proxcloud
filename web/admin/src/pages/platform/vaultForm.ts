// vaultForm.ts: the settings of a fresh Managed Vault (platformlife.VaultSpec), the client-side copy of its checks, and
// the answer of GET …/vault. The API checks again; its refusal does not name the setting, so this copy does.
import { cidr4, ip4, type BOM, type Installation, type Problem } from "./model"

export type VaultSpec = {
  enabled: boolean
  host?: string; address?: string; portalSources?: string[]; replicas?: number; sizeGiB?: number; snapshotBudgetGiB?: number
  tls?: { mode: string; acmeEmail?: string }
  native?: { publicAddress: string; portalAddress: string; portalHost: string; publicCertificateSecret: string; edgeClientTrustSecret: string; tlsSecret: string }
}
// The saved record of the installation, as far as the page reads it. native.deploymentUid: a completed enrollment.
export type VaultRecord = { onboarding?: { operation: string; phase: string; namespaceUid?: string; replicas?: number }; native?: { tlsSecret?: string; deploymentUid?: string; ui?: boolean } }
// platformlife.VaultSiteStatus: names, numbers and times only.
export type VaultSiteStatus = {
  rev: number; operation?: string; phase: string; next?: string; sealId?: string; snapshotBudgetGiB?: number; continuity: boolean; journalSequence?: number
  workload?: { clusterId: string; volumeHandle: string; haStage?: string }
  backup?: { warn: boolean; critical: boolean; reason?: string; running: boolean; lastAttempt?: string; lastGood?: string; lastGoodBytes?: number; copies: number; retentionDays?: number }
  custody?: { recipient: string; kitSha256: string; issuedAt?: string; expiresAt?: string; confirmedAt?: string }
  lastExport?: { completedAt: string; bytes: number; sha256: string }
  recovery?: string; providerId?: string
  certificates?: { expiresAt: string; warn: boolean; renewing: boolean } // the private ones, not the public one
  metering?: boolean // false: this portal records no Vault usage, so no rate is charged
}
export type VaultProgress = { phase: string; waiting?: string }
// platformlife.VaultVoter, as the cluster and the active voter say it now.
export type VaultVoter = { name: string; machine?: string; host?: string; leader: boolean; ready: boolean; voter: boolean; healthy: boolean }
// platformlife.VaultRecoveryView: what a recovery would restore, the open case and the last one. phase is empty without a case.
export type VaultRecoveryView = {
  phase: string; caseId?: string; waiting?: string; closedAt?: string
  snapshots: { takenAt: string; bytes: number }[]; selected?: { takenAt: string; bytes: number }
  projects: string[]; review: string[]
  last?: { caseId: string; snapshot: string; closedAt: string; openedAt: string; abandoned: boolean }
}

export type VaultForm = {
  replicas: "1" | "3"; host: string; address: string; portalSources: string; sizeGiB: string; snapshotBudgetGiB: string
  native: boolean; publicAddress: string; portalAddress: string; portalHost: string
  tlsMode: "" | "upload" | "acme-dns-cloudflare"; acmeEmail: string
  publicCertificateSecret: string; edgeClientTrustSecret: string; tlsSecret: string
}
export const emptyVaultForm: VaultForm = {
  replicas: "1", host: "", address: "", portalSources: "", sizeGiB: "16", snapshotBudgetGiB: "",
  native: false, publicAddress: "", portalAddress: "", portalHost: "", tlsMode: "upload", acmeEmail: "",
  publicCertificateSecret: "", edgeClientTrustSecret: "", tlsSecret: "vault-edge-tls-1",
}

// The Secret that the portal fills when it keeps the public certificate (stageVaultTLS).
export const managedCertificateSecret = (id: string) => `bao-${id}-public-tls`

const sources = (s: string) => s.split(/[\s,]+/).filter(Boolean).map((a) => (a.includes("/") ? a : `${a}/32`))

export function vaultFormToSpec(f: VaultForm, id: string): VaultSpec {
  return {
    enabled: true, host: f.host.trim().toLowerCase(), address: f.address.trim(), portalSources: sources(f.portalSources), replicas: Number(f.replicas),
    sizeGiB: Number(f.sizeGiB), snapshotBudgetGiB: Number(f.snapshotBudgetGiB),
    ...(f.native && f.tlsMode ? { tls: { mode: f.tlsMode, ...(f.tlsMode === "upload" ? {} : { acmeEmail: f.acmeEmail.trim() }) } } : {}),
    ...(f.native ? { native: {
      publicAddress: f.publicAddress.trim(), portalAddress: f.portalAddress.trim(), portalHost: f.portalHost.trim().toLowerCase(),
      publicCertificateSecret: f.tlsMode ? managedCertificateSecret(id) : f.publicCertificateSecret.trim(),
      edgeClientTrustSecret: f.edgeClientTrustSecret.trim(), tlsSecret: f.tlsSecret.trim(),
    } } : {}),
  }
}

const HOST = /^(?=.{1,253}$)([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)+[a-z]([-a-z0-9]{0,61}[a-z0-9])?$/
const SECRET = /^(?=.{1,253}$)([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)*[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$/
export const secretNameOK = (s: string) => SECRET.test(s)
const whole = (s: string) => (/^\d+$/.test(s.trim()) ? Number(s.trim()) : NaN)
// vaultCopySize in internal/platformlife: a copy counts as the disk, at most 78 GiB; the budget holds six.
const minBudget = (size: number) => 6 * Math.min(size, 78)

// vaultProblems lists what validateVault would refuse, each under the id of its input.
export function vaultProblems(f: VaultForm, installation: Pick<Installation, "id" | "spec">): Problem[] {
  const out: Problem[] = []
  const bad = (field: string, message: string) => out.push({ field, message })
  const s = vaultFormToSpec(f, installation.id), spec = installation.spec, store = spec.objectStore
  const [first, last] = (spec.clusters[0]?.metallbRange ?? "").split("-").map(ip4)
  const inPool = (a: number) => a >= first && a <= last
  const taken = [spec.access?.argocd?.address, store?.gatewayIP, spec.registry?.address, spec.sandbox?.proxyAddress].filter(Boolean)
  // vaultPlacement: the machines that the group always has must be on three hosts.
  const system = spec.clusters[0]?.nodeGroups?.find((g) => g.name === "system"), always = (system?.autoscale?.enabled ? system.autoscale.min : system?.count) ?? 0
  if (f.replicas === "3" && new Set((system?.nodes ?? []).slice(0, always).filter(Boolean)).size < 3) {
    bad("vault-replicas", "Three voters need three machines in the group system, on three different Proxmox hosts, also as the autoscaler's minimum. Change the group in step 1 and apply first.")
  }
  if (!HOST.test(s.host!) || [store?.host, spec.registry?.host].includes(s.host)) bad("vault-host", "A DNS name of its own, such as vault.example.org.")
  if (!inPool(ip4(s.address!)) || taken.includes(s.address)) bad("vault-address", "One free IPv4 address inside the load balancer range.")
  const fence = (store?.adminSources?.length ? store.adminSources : spec.seed.apiSources ?? []).map((c) => cidr4(c))
  const from = s.portalSources!
  if (!from.length || from.length > 32 || new Set(from).size !== from.length || from.some((c) => cidr4(c)?.bits !== 32)) bad("vault-sources", "One to 32 different IPv4 addresses.")
  else if (from.some((c) => { const a = cidr4(c)!.first; return inPool(a) || !fence.some((n) => n && a >= n.first && a <= n.last) })) {
    bad("vault-sources", "Each address must be inside the admin sources of the object store (the seed API sources of step 1) and outside the load balancer range.")
  }
  const size = whole(f.sizeGiB), budget = whole(f.snapshotBudgetGiB)
  if (!(size >= 16 && size <= 4096)) bad("vault-size", "A whole number of GiB from 16 to 4096.")
  else if (!(budget >= minBudget(size) && budget <= (store?.internalCapacityGiB ?? 0))) {
    bad("vault-budget", `At least ${minBudget(size)} GiB (six copies) and at most the internal store's ${store?.internalCapacityGiB ?? 0} GiB.`)
  }
  const n = s.native
  if (n) {
    if (!inPool(ip4(n.publicAddress)) || taken.includes(n.publicAddress) || n.publicAddress === s.address) bad("vault-public", "Another free IPv4 address inside the load balancer range.")
    if (Number.isNaN(ip4(n.portalAddress)) || [s.address, n.publicAddress, ...taken].includes(n.portalAddress)) bad("vault-portal", "The IPv4 address of the portal's Vault listener, different from the addresses above.")
    if (!HOST.test(n.portalHost) || n.portalHost === s.host) bad("vault-portal-host", "The DNS name on that listener's certificate, different from the Vault name.")
    const names = [n.publicCertificateSecret, n.edgeClientTrustSecret, n.tlsSecret]
    ;["vault-public-secret", "vault-trust-secret", "vault-bundle"].forEach((id, i) => {
      if (!SECRET.test(names[i]) || names.indexOf(names[i]) !== i) bad(id, "The name of a Kubernetes Secret, a different one in each field.")
    })
    if (f.tlsMode === "acme-dns-cloudflare" && !/^[^@\s]+@[^@\s]+\.[^@\s]+$/.test(f.acmeEmail.trim())) bad("vault-email", "A valid email address for the account at Let's Encrypt.")
  }
  return out
}

export const vaultChart = (bom?: BOM) => bom?.components.find((c) => c.feature === "vault")?.chart.version

// Why a fresh Vault cannot be prepared here (vaultFreshSpec). Empty: nothing that the page can see is missing.
export function vaultMissing(installation: Installation, bom?: BOM): string[] {
  const st = installation.status
  return [
    ...(vaultChart(bom) ? [] : [`Release ${bom?.release ?? st.bom?.release}, which this platform runs, does not include Managed Vault. It can start after an upgrade to a release that pins the Vault chart.`]),
    ...(st.phase === "ready" && !st.targetBom ? [] : ["The platform must be ready, with no unfinished run or upgrade."]),
    ...(installation.spec.objectStore?.enabled && st.providers?.objectStorage ? [] : ["The managed object store holds the backups of Vault. Switch it on in step 1 and apply."]),
  ]
}

// Phases that vault/continue goes on from, and the ones where the voter does not run yet.
export const CONTINUE_PHASES = ["raft_claim_pending", "starting_voter", "verifying_voter", "removing_bootstrap", "joining_voters", "running", "enrolling"]
const BEFORE_VOTER = ["not_prepared", "creating_namespace", "namespace_prepared", "creating_raft_claim", "raft_claim_pending", "starting_voter", "verifying_voter", "removing_bootstrap", "abandoning", "joining_voters"]
export const voterRuns = (phase: string) => !BEFORE_VOTER.includes(phase)

export const PHASE_LABEL: Record<string, string> = {
  not_prepared: "Not prepared", creating_namespace: "Namespace uncertain", namespace_prepared: "Namespace prepared", creating_raft_claim: "Disk claim uncertain",
  raft_claim_pending: "Disk claim prepared", starting_voter: "Starting the voter", verifying_voter: "Checking the voter", removing_bootstrap: "Restarting the voter",
  running: "Voter runs", enrolling: "Enrolling the voter", joining_voters: "Starting the other voters", abandoning: "Being abandoned",
  awaiting_custody: "Recovery kit needed", awaiting_custody_answer: "Recovery kit not confirmed", awaiting_snapshot: "First snapshot needed", backup_stale: "Backup is stale",
  ready: "Ready to publish", published: "Published", journal_pending: "Journal change open", continuity_unavailable: "Continuity storage unavailable",
  maintenance_off: "Maintenance jobs off", recovery: "In recovery", record_inconsistent: "Record inconsistent", withdrawn: "Out of service",
  restarting_voters: "Restarting the voters", voters_current: "Every voter is current",
  renewing_certificates: "Renewing the certificates", certificates_current: "The certificates are new",
  // A recovery case.
  recovery_fenced: "Vault is closed, the old voter still runs", source_stopped: "The old voter is stopped", target_claimed: "The new disk is claimed", starting_target: "Checking the empty voter on the new disk",
  target_ready: "Ready to restore", restore_posting: "Restoring the snapshot", restore_stopped: "Nothing was sent", restore_uncertain: "The outcome of the restore is not known",
  rebuild_grants: "Restored, starting the voter again", replay_journal: "Restored, starting the voter again", owner_review: "Restored, starting the voter again",
  settling_projects: "Settling the access of each project", taking_backup: "Backing up the restored Vault", releasing: "Opening Vault", finished: "Finished",
}

export const voterHealth = (v: VaultVoter) => (!v.ready ? "its pod is not ready" : !v.voter ? "not counted as a voter yet" : v.healthy ? "caught up" : "not heard from lately or not caught up")
