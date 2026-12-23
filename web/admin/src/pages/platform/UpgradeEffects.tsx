// What customers notice of a platform upgrade: the plan's effects, and the customer services that have one replica, which
// a restart of one machine stops. Shown before the button that starts the upgrade.
import { Link } from "react-router-dom"
import { useAdminList } from "@/lib/hooks"
import { LINK } from "@/pages/setup/common"
import type { Installation, Upgrade } from "./model"

type Row = {
  id: string; serviceId?: string; project?: { name?: string }
  data?: { cluster?: { name?: string; cp_replicas?: number; cp_replicas_live?: number }; database?: { name?: string; replicas?: number } }
}

// The control plane replicas that run; a row from before the live count has only those asked for.
const planes = (r: Row) => Number(r.data?.cluster?.cp_replicas_live ?? r.data?.cluster?.cp_replicas)
// High availability was turned on and is not there yet: until it is, a restart of one machine stops the API.
const pending = (r: Row) => planes(r) < 2 && Number(r.data?.cluster?.cp_replicas) > 1

function Single({ label, rows }: { label: string; rows: Row[] }) {
  if (!rows.length) return null
  return (
    <details>
      <summary className="cursor-pointer underline underline-offset-4">{rows.length} {label}</summary>
      <ul aria-label={label} className="list-disc pl-5">
        {rows.map((r) => (
          <li key={r.id}>
            <Link to={`/clients/cloud-resources/${r.id}`} className={LINK}>{r.data?.cluster?.name || r.data?.database?.name || r.id}</Link>
            {r.project?.name ? ` in project ${r.project.name}` : ""}
            {pending(r) ? `: high availability is turned on and not there yet, ${planes(r)} of ${r.data?.cluster?.cp_replicas} replicas run` : ""}
          </li>
        ))}
      </ul>
    </details>
  )
}

export function UpgradeEffects({ installation, upgrade }: { installation: Installation; upgrade: Upgrade }) {
  const providers = installation.status.providers
  const k8s = useAdminList<Row>("/admin/cloud-resource?type=KUBERNETES_CLUSTER", !!providers?.kubernetes)
  const dbs = useAdminList<Row>("/admin/cloud-resource?type=DATABASE_CLUSTER", !!providers?.database)
  const clusters = (k8s.data?.data ?? []).filter((r) => r.serviceId === providers?.kubernetes && planes(r) < 2)
  const databases = (dbs.data?.data ?? []).filter((r) => r.serviceId === providers?.database && r.data?.database && Number(r.data.database.replicas ?? 1) === 1)
  const error = k8s.error ?? dbs.error
  const c = installation.spec.clusters[0]
  const nodes = [...new Set([c.controlPlane.node, ...c.nodeGroups.flatMap((g) => g.nodes)])]
  const alone = c.nodeGroups.filter((g) => ["kamaji", "dbaas"].includes(g.name) && ((g.autoscale?.enabled && g.autoscale.min) || g.count) === 1).map((g) => g.name)
  const effects = upgrade.effects ?? []
  // The portal offers clusters several replicas only on three members of etcd that are not all on one machine.
  const noHA = c.etcdMembers === 1 ? "this platform keeps one member of etcd" : alone.includes("kamaji") ? "the group kamaji has one machine" : ""
  return (
    <div className="grid gap-2">
      {effects.length ? (
        <div className="overflow-x-auto">
          <table className="w-full text-left text-xs">
            <caption className="pb-1 text-left text-sm font-semibold">What customers notice</caption>
            <thead><tr className="border-b"><th scope="col" className="py-1 pr-3">Service</th><th scope="col">During this upgrade</th></tr></thead>
            <tbody>
              {effects.map((e) => (
                <tr key={e.service} className="border-b align-top last:border-0">
                  <td className="py-1 pr-3">{e.service}</td>
                  <td>{e.interrupts ? <span className="font-semibold">Tell these customers first. </span> : null}{e.what}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : null}
      <div role="group" aria-label="Services with one replica" className="grid gap-1">
        {error ? <p role="alert">The services with one replica could not be read: {error.message}</p>
          : k8s.isLoading || dbs.isLoading ? <p>Reading which services have one replica…</p>
            : clusters.length + databases.length ? (
              <>
                <p>
                  <span className="font-semibold">With one replica:</span>{" "}
                  {upgrade.parts?.length
                    ? "each of these is away while the machine it runs on is replaced."
                    : "this upgrade does not stop these unless the table says so. A restart of the machine they run on does."}{" "}
                  After the upgrade their owners can change that on the service's own page, with {noHA ? "" : "“Turn on high availability” or "}“Scale replicas”.
                  {clusters.length && noHA ? ` Clusters cannot have several here: ${noHA}.` : ""}
                </p>
                <Single label={clusters.length === 1 ? "Kubernetes cluster with one control plane replica" : "Kubernetes clusters with one control plane replica"} rows={clusters} />
                <Single label={databases.length === 1 ? "database with one instance" : "databases with one instance"} rows={databases} />
              </>
            ) : <p>No Kubernetes cluster and no database of a customer runs with one replica.</p>}
      </div>
      {nodes.length === 1 ? (
        <p>All machines of this platform are on the Proxmox node <span className="font-mono">{nodes[0]}</span>. A restart of that node stops every service on the platform, also those with several replicas.</p>
      ) : alone.length ? (
        <p>One machine in {alone.map((g, i) => <span key={g}>{i ? " and in " : ""}<span className="font-mono">{g}</span></span>)}: a restart of it stops every service of that group, also those with several replicas.</p>
      ) : null}
    </div>
  )
}
