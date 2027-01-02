import { useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"

import { LoadError } from "@/components/load-error"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { apiFetch } from "@/lib/api"
import { fmtDateTime } from "@/lib/format"
import { useManageRegistry, type RegistryTarget } from "./useRegistry"

type Mirror = {
  host: string; username?: string; updatedAt: string; state: string; checkedAt?: string
  last429?: string; retryAt?: string; limit?: string; remaining?: string
}
type List = {
  mirrors: Mirror[]
  settings: { enabled: boolean; hosts: string[]; anyPublic: boolean; anonymous: boolean; max: number }
}
const warning = "Public images only. Anonymous pulls share the upstream limit with everyone behind this site's address (Docker Hub: 100 pulls in 6 hours) and may be refused (429)."

export function Mirrors({ pid, target, prefix }: { pid: string; target: RegistryTarget; prefix: string }) {
  const manage = useManageRegistry(pid)
  const qc = useQueryClient()
  const path = `/project/${pid}/registry/mirrors`
  const list = useQuery({ queryKey: ["registry", pid, "mirrors", ...target.key], queryFn: () => apiFetch<List>(path + target.search, { cloud: target.cloud }) })
  const [editing, setEditing] = useState<Mirror>()
  const [host, setHost] = useState("")
  const [anonymous, setAnonymous] = useState(false)
  const [username, setUsername] = useState("")
  const [password, setPassword] = useState("")
  const [testImage, setTestImage] = useState("")
  const [confirm, setConfirm] = useState("")
  const remove = useMutation({
    mutationFn: (host: string) => apiFetch(`${path}/${encodeURIComponent(host)}?confirm=${encodeURIComponent(host)}${target.search.replace("?", "&")}`, { method: "DELETE", cloud: target.cloud }),
    onSuccess: () => {
      setConfirm(""); edit(); toast.success("Removal scheduled. Cached tags are removed after existing passes expire.")
      void qc.invalidateQueries({ queryKey: ["registry", pid] })
    },
  })
  function edit(m?: Mirror) {
    setEditing(m); setHost(m?.host ?? ""); setUsername(m?.username ?? ""); setPassword(""); setTestImage(""); setAnonymous(!!m && !m.username && !!list.data?.settings.anonymous)
  }
  const save = useMutation({
    mutationFn: () => apiFetch<Mirror>(`${path}/${encodeURIComponent(host)}${target.search}`, {
      method: "PUT", cloud: target.cloud, body: anonymous ? { anonymous: true, testImage } : { username, password, testImage },
    }),
    onSuccess: () => {
      edit(); toast.success("Mirror saved")
      void qc.invalidateQueries({ queryKey: ["registry", pid] })
    },
    onSettled: () => setPassword(""),
  })
  if (list.error) return <LoadError subject="mirrors" error={list.error} retry={() => void list.refetch()} />
  if (!list.data) return <p role="status">Loading mirrors…</p>
  const { settings, mirrors } = list.data
  // registry.k8s.io takes no login: with anonymous pulls refused there is nothing the project can change.
  const off = (m: Mirror) => !settings.enabled || (!settings.anyPublic && !settings.hosts.includes(m.host)) || (m.host === "registry.k8s.io" && !settings.anonymous)
  // No login and anonymous pulls refused: the worker skips this mirror though the switch is on.
  const loginRefused = (m: Mirror) => !settings.anonymous && !m.username && !off(m)
  return (
    <div className="grid gap-4 text-sm">
      <p>Pull a tag to cache the linux/amd64 image. Storage counts toward the project quota and bill. Everyone with project pull access can use these images, even after the upstream login expires.</p>
      <p>New mirrors remove tags unused for 7 days. Change the rules or turn cleanup off under Life cycle. See Images for cached tags and their pull history.</p>
      {mirrors.map((m) => (
        <section className="grid gap-2 border bg-card p-4" key={m.host}>
          <h3 className="font-semibold">{m.host} · <span className={m.state === "ready" || m.state === "pending" ? "" : "text-destructive-text"}>{m.state}</span></h3>
          <code className="wrap-anywhere select-all">{prefix}/mirror/{m.host}/{m.host === "docker.io" ? "library/nginx:1.27" : "owner/image:tag"}</code>
          <p>{m.username ? `Login: ${m.username}` : warning} · Updated {fmtDateTime(m.updatedAt)}</p>
          {m.checkedAt && <p>Checked {fmtDateTime(m.checkedAt)}{m.limit && ` · ${m.remaining ?? "?"} of ${m.limit} remaining`}</p>}
          {m.last429 && <p>Last rate limit (429): {fmtDateTime(m.last429)}</p>}
          {m.retryAt && <p>Retry after {fmtDateTime(m.retryAt)}</p>}
          {off(m) && m.state !== "removing" && <p>The operator has switched this mirror off. Automatic cleanup is paused: cached images stay and are billed until you delete them or remove the mirror.</p>}
          {loginRefused(m) && m.state !== "removing" && <p>The operator turned anonymous mirrors off: this mirror has no login, so automatic cleanup is paused. Cached images stay and are billed. Change login to add one and resume.</p>}
          {manage && m.state !== "removing" && <div className="flex flex-wrap items-center gap-2">
            {!off(m) && <Button variant="outline" disabled={save.isPending || remove.isPending} onClick={() => edit(m)}>Change login</Button>}
            {confirm !== m.host ? <Button variant="ghost" disabled={save.isPending || remove.isPending} onClick={() => setConfirm(m.host)}>Remove mirror</Button> : <>
              <p>Remove this mirror and all cached tags? Storage remains billed until untagged images are reclaimed.</p>
              <Button variant="destructive" disabled={remove.isPending} onClick={() => remove.mutate(m.host)}>Remove mirror and cache</Button>
              <Button variant="outline" disabled={remove.isPending} onClick={() => setConfirm("")}>Cancel</Button>
              {remove.error && <p role="alert">{remove.error.message}</p>}
            </>}
          </div>}
        </section>
      ))}
      {manage && settings.enabled && (editing || mirrors.length < settings.max) && (
        <form className="grid max-w-xl gap-3 border p-4" onSubmit={(e) => { e.preventDefault(); save.mutate() }}>
          <h3 className="font-semibold">{editing ? "Change login" : "Add a mirror"}</h3>
          <label>Upstream hostname
            <Input list="mirror-hosts" value={host} readOnly={!!editing} required autoComplete="off" onChange={(e) => { setHost(e.target.value.trim().toLowerCase()); setPassword("") }} />
            <datalist id="mirror-hosts">{settings.hosts.map((h) => <option key={h} value={h} />)}</datalist>
          </label>
          <p>{settings.hosts.join(", ")}{settings.anyPublic && " · Other public registries (HTTPS only)"}</p>
          {settings.anonymous && <label><input type="checkbox" checked={anonymous} onChange={(e) => { setAnonymous(e.target.checked); setPassword("") }} /> No login. {warning}</label>}
          {!anonymous && <>
            <p>Use a pull-only account. GitHub requires a classic token with read:packages, Docker Hub a read-only token, and Quay a robot with Read. For registry.k8s.io select No login.</p>
            <label>User<Input value={username} autoComplete="off" required onChange={(e) => setUsername(e.target.value)} /></label>
            <label>Access token<Input type="password" value={password} autoComplete="new-password" required onChange={(e) => setPassword(e.target.value)} /></label>
          </>}
          <label>Test image {anonymous && "(optional)"}<Input value={testImage} placeholder="owner/image:tag" required={!anonymous} onChange={(e) => setTestImage(e.target.value)} /></label>
          {save.error && <p role="alert">{save.error.message}</p>}
          <div className="flex gap-2">
            <Button type="submit" disabled={save.isPending || remove.isPending || (!settings.anyPublic && !settings.hosts.includes(host)) || (!editing && mirrors.some((m) => m.host === host))}>Save mirror</Button>
            {editing && <Button type="button" variant="outline" disabled={save.isPending} onClick={() => edit()}>Cancel</Button>}
          </div>
        </form>
      )}
    </div>
  )
}
