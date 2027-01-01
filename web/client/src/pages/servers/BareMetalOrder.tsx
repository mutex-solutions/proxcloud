// The order of a physical server. What can be chosen, and what a class costs, come from GET /baremetal/offers: the price
// is the one that a delivered server is charged by, not an estimate made here.
import { useRef, useState, type FormEvent } from "react"
import { Link, useNavigate } from "react-router-dom"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { ServerCog } from "lucide-react"
import { EmptyState } from "@/components/empty-state"
import { PageHeader } from "@/components/layout/PageHeader"
import { Button } from "@/components/ui/button"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import {
  Select, SelectContent, SelectItem, SelectTrigger, SelectValue,
} from "@/components/ui/select"
import { Textarea } from "@/components/ui/textarea"
import { ApiError, apiFetch, newIdempotencyKey } from "@/lib/api"
import { IMAGE_ISO, bareMetalKey, bareMetalPath, gpuText, useBareMetalOffers, type BareMetalOrder, type BareMetalServer } from "@/lib/baremetal"
import { fmtGiB, fmtMiB, fmtMoney } from "@/lib/format"
import { useCloudList, useProjectId } from "@/lib/hooks"
import { BareMetalCrumbs } from "./BareMetalPage"

const HOST_NAME = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/
const PASTE = "__paste__"
// The one there is needs no choice.
const only = (list: { id: string }[] = []) => (list.length === 1 ? list[0].id : "")

function Choice({ id, label, value, options, onChange }: {
  id: string; label: string; value: string; options: { id: string; name: string }[]; onChange: (id: string) => void
}) {
  return (
    <div className="grid gap-2">
      <Label htmlFor={id}>{label}</Label>
      <Select value={value} onValueChange={onChange}>
        <SelectTrigger id={id} className="w-full"><SelectValue placeholder="Choose one" /></SelectTrigger>
        <SelectContent>{options.map((o) => <SelectItem key={o.id} value={o.id}>{o.name}</SelectItem>)}</SelectContent>
      </Select>
    </div>
  )
}

export default function BareMetalOrderPage() {
  const pid = useProjectId()
  const navigate = useNavigate()
  const qc = useQueryClient()
  const offers = useBareMetalOffers(pid)
  const keypairs = useCloudList(pid, "KEYPAIR")
  const keyNames = (keypairs.data ?? []).map((k) => (k.data?.keypair?.name as string) ?? k.name ?? "").filter(Boolean)
  const [name, setName] = useState("")
  const [classId, setClassId] = useState("")
  const [imageId, setImageId] = useState("")
  const [networkId, setNetworkId] = useState("")
  const [key, setKey] = useState("")
  const [publicKey, setPublicKey] = useState("")
  // One Idempotency-Key per order, kept with the body it was sent with: pressed again after a timeout, it cannot take a
  // second machine.
  const submission = useRef<{ key: string; body: string } | null>(null)
  const order = useMutation({
    mutationFn: (body: BareMetalOrder) => {
      const json = JSON.stringify(body)
      if (submission.current?.body !== json) submission.current = { key: newIdempotencyKey(), body: json }
      return apiFetch<BareMetalServer>(bareMetalPath(pid), { body, headers: { "Idempotency-Key": submission.current.key } })
    },
    onSuccess: (server) => {
      submission.current = null
      toast.success(`Server "${server.name}" is ordered`)
      void qc.invalidateQueries({ queryKey: bareMetalKey(pid) })
      navigate(`/p/${pid}/physical-servers/${encodeURIComponent(server.id)}`)
    },
    // The stock and the limit may be what changed.
    onError: () => void offers.refetch(),
  })

  const header = <PageHeader title="Order a physical server" breadcrumb={<BareMetalCrumbs page="Order" />} />
  const o = offers.data
  if (!o) {
    return (
      <>
        {header}
        {offers.isPending ? <p role="status">Loading…</p> : (
          <EmptyState
            icon={ServerCog}
            title="No physical server can be ordered now"
            hint={offers.error?.message}
            action={<Button variant="outline" onClick={() => void offers.refetch()}>Retry</Button>}
          />
        )}
      </>
    )
  }

  // Without an answer the order may have been placed, and may be what took the last machine: pressed again, it answers
  // with that order.
  const lost = order.isError && !(order.error instanceof ApiError && order.error.status < 500)
  const chosen = o.classes.find((c) => c.id === classId && (c.available || lost))
  const images = chosen?.gpuCount ? o.images.filter((i) => i.gpu) : o.images
  const image = images.some((i) => i.id === imageId) ? imageId : only(images)
  const ownISO = image === IMAGE_ISO
  const network = networkId || only(o.networks)
  const login = key || (!keypairs.isLoading && !keyNames.length ? PASTE : "")
  const full = !lost && o.used >= o.limit
  const badName = !!name && !HOST_NAME.test(name)
  const ready = HOST_NAME.test(name) && chosen && image && network && (ownISO || (login === PASTE ? publicKey.trim() : login)) && !full
  const submit = (e: FormEvent) => {
    e.preventDefault()
    if (!ready || order.isPending) return
    order.mutate({
      name, class: chosen.id, image, networkId: network,
      ...(ownISO ? {} : login === PASTE ? { sshPublicKey: publicKey.trim() } : { keyName: login }),
    })
  }

  return (
    <>
      {header}
      <form className="grid max-w-3xl gap-6" onSubmit={submit}>
        <p className="text-sm text-muted-foreground">
          This project rents {o.used} of the {o.limit} physical servers it may have.
          {full && " Return one, or ask your platform operator for more. A returned server counts until its disks are erased."}
        </p>
        <fieldset className="grid gap-3">
          <legend className="mb-2 text-sm font-medium">Server class</legend>
          {o.classes.length === 0 && <p className="text-sm text-muted-foreground">No class has a price for this project yet. Ask your platform operator.</p>}
          {o.classes.map((c) => (
            <label key={c.id} className="flex items-center gap-3 border border-border-strong bg-card p-4 text-sm has-checked:border-primary has-disabled:text-muted-foreground">
              <input type="radio" name="class" className="size-4 accent-primary" value={c.id} checked={chosen?.id === c.id} disabled={!c.available} onChange={() => setClassId(c.id)} />
              <span className="grid flex-1 gap-0.5">
                <span className="font-medium">{c.name}</span>
                <span className="text-xs text-muted-foreground">
                  {c.vcpus} vCPUs · {fmtMiB(c.ramMb)} RAM · {fmtGiB(c.diskGb)} disk{gpuText(c) && ` · ${gpuText(c)}`}{c.available ? "" : " · none free now"}
                </span>
              </span>
              {c.monthlyPrice !== undefined && <span className="font-mono text-[0.8125rem]">{fmtMoney(c.monthlyPrice, c.currency)} /mo</span>}
            </label>
          ))}
        </fieldset>
        <div className="grid gap-4 sm:grid-cols-2">
          <div className="grid content-start gap-2">
            <Choice id="metal-image" label="Image" value={image} options={images} onChange={setImageId} />
            {images.length === 0 && <p className="text-xs text-muted-foreground">No image is approved for servers with GPUs yet. Ask your platform operator.</p>}
          </div>
          <div className="grid content-start gap-2">
            <Choice
              id="metal-network" label="Network" value={network} onChange={setNetworkId}
              options={o.networks.map((n) => ({ id: n.id, name: n.cidr ? `${n.name} (${n.cidr})` : n.name }))}
            />
            {o.networks.length === 0 && (
              <p className="text-xs text-muted-foreground">
                No network of this project can take a physical server. <Link className="underline underline-offset-4" to={`/p/${pid}/networks`}>Create one</Link> without DHCP at this location.
              </p>
            )}
          </div>
        </div>
        {ownISO ? (
          <p className="text-sm text-muted-foreground">
            The order holds a server and its address, and nothing is charged yet. The server's page then shows the values for your answer file and takes the ISO, as a URL with its SHA-256 or from your ISO library. The installer must run unattended: there is no console. An order without its ISO is returned after 24 hours.
          </p>
        ) : (
          <div className="grid gap-2">
            <Choice
              id="metal-key" label="SSH key" value={login} onChange={setKey}
              options={[...keyNames.map((k) => ({ id: k, name: k })), { id: PASTE, name: "Paste a public key" }]}
            />
            {login === PASTE && (
              <Textarea aria-label="Public key" className="font-mono text-xs" spellCheck={false} placeholder="ssh-ed25519 AAAA…" value={publicKey} onChange={(e) => setPublicKey(e.target.value)} />
            )}
            <p className="text-xs text-muted-foreground">It is the only way to log in, and it cannot be changed here later. There is no console and no password.</p>
          </div>
        )}
        <div className="grid gap-2">
          <Label htmlFor="metal-name">Host name</Label>
          <Input id="metal-name" autoComplete="off" spellCheck={false} maxLength={63} value={name} aria-invalid={badName} aria-describedby="metal-name-rule" onChange={(e) => setName(e.target.value)} />
          <p id="metal-name-rule" className={badName ? "text-xs text-destructive-text" : "text-xs text-muted-foreground"}>
            Lowercase letters, digits and hyphens. It starts and ends with a letter or digit.
          </p>
        </div>
        <p className="text-sm text-muted-foreground">
          {chosen?.monthlyPrice !== undefined && <><span className="font-medium text-foreground">{fmtMoney(chosen.monthlyPrice, chosen.currency)} a month</span> at your project's price plan, before tax. </>}
          The charge starts when the server is delivered and ends when you return it. A server that is switched off is still charged.
        </p>
        {order.isError && <p role="alert" className="text-sm text-destructive-text">{order.error.message}</p>}
        <div className="flex gap-2">
          <Button type="submit" disabled={!ready || order.isPending}>{order.isPending ? "Ordering…" : "Order server"}</Button>
          <Button type="button" variant="outline" asChild><Link to={`/p/${pid}/physical-servers`}>Cancel</Link></Button>
        </div>
      </form>
    </>
  )
}
