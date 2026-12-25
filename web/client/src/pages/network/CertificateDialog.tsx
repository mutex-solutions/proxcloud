// The one form for a certificate: the portal gets it (names, how each domain is proved), or its chain and key are uploaded.
// It edits no load balancer: the API takes a balancer's configuration only as a whole, so a listener added meanwhile would go. The same form gives a certificate that exists new content, lets the portal renew an uploaded one, or
// changes the names of one it renews; the id stays, so no listener is edited.
import { useId, useRef, useState } from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
import {
  Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle,
} from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { Spinner } from "@/components/ui/spinner"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { Textarea } from "@/components/ui/textarea"
import { ApiError, apiFetch } from "@/lib/api"
import {
  type CertificateOptions, type LBCertificate, type TodoItem, askedNames, certificateHosts, certificateNames, certificatesKey, nameFor, neededItems, parseNames, useCertificateOptions,
} from "./certificates"
import { TokenWay } from "./DnsTokens"
import { TodoItems } from "./TodoItems"

const KEY_TYPES = [["ecdsa-p256", "ECDSA P-256"], ["rsa-2048", "RSA 2048, for old clients"]] as const
const MAX_NAMES = 20
// An address is no name the authority takes: a certificate that holds one keeps being uploaded.
const isAddress = (name: string) => /^[\d.]+$|:/.test(name)

// mode: "new"; "replace" uploads new content for target; "managed" is what the portal gets for target from now on.
// onCreated is of a page that uses the new certificate itself.
export function CertificateDialog({ pid, mode, target, onClose, onCreated }: {
  pid: string; mode: "new" | "replace" | "managed"; target?: LBCertificate; onClose: () => void; onCreated?: (c: LBCertificate) => void
}) {
  const qc = useQueryClient()
  const nameId = useId(), chainId = useId(), keyId = useId(), namesId = useId()
  const options = useCertificateOptions(pid)
  const authorities = options.data?.authorities ?? []
  const [tab, setTab] = useState<string>("get")
  const get = mode === "managed" || (mode === "new" && authorities.length > 0 && tab === "get")

  const [name, setName] = useState("")
  const [chain, setChain] = useState("")
  const [key, setKey] = useState("")
  const held = target ? askedNames(target) ?? certificateNames(target) : []
  const addresses = held.filter(isAddress)
  const [text, setText] = useState(() => held.filter((n) => !isAddress(n)).join("\n"))
  const names = parseNames(text)
  const [asked, setAsked] = useState(mode === "managed" ? names : [])
  const [authority, setAuthority] = useState(target?.acme?.authority ?? "")
  const [keyType, setKeyType] = useState(target?.acme?.keyType ?? "ecdsa-p256")
  // The names the API said the certificate would lose, of which generation, and the consent to that.
  const [lost, setLost] = useState<{ names: string[]; generation?: number }>({ names: [] })
  const [acceptLost, setAcceptLost] = useState(false)
  // One turn is one input: an answer to an earlier one changes nothing here, nor after the dialog closed.
  const turn = useRef(0)
  const forget = () => { turn.current++; setLost({ names: [] }); setAcceptLost(false) }
  const close = () => { turn.current++; onClose() }

  const suggested = nameFor(names[0] ?? "", (qc.getQueryData<LBCertificate[]>(certificatesKey(pid)) ?? []).map((c) => c.name))
  const authorityOf = authorities.find((a) => a.id === authority) ?? authorities[0]

  // How each domain is proved. It changes nothing, and is asked again while something is to be done. Its first answer, which
  // may be that the weekly limit is used, is on the page before the certificate can be asked for.
  const checked = get && asked.length > 0 && asked.length <= MAX_NAMES && asked.join() === names.join()
  const check = useQuery({
    queryKey: ["certificate-check", pid, authorityOf?.id, asked], // each authority has limits of its own
    queryFn: async () => (await apiFetch<TodoItem[] | null>(`/project/${pid}/certificates/check`, { method: "POST", body: { names: asked, authority: authorityOf?.id } })) ?? [],
    enabled: checked,
    staleTime: 0, gcTime: 0, retry: false,
    // Also beside a token that a CNAME record can replace: who adds the record sees here when the token is free to go.
    refetchInterval: (q) => (neededItems(q.state.data).length || q.state.data?.some((i) => i.kind === "dns-token" && i.values?.length) ? 10_000 : false),
  })
  const mayAsk = !get || (checked && !!check.data)
  const lookUp = () => { if (checked) void check.refetch(); else setAsked(names) }
  const provider = options.data?.providers?.[0]

  const save = useMutation({
    mutationFn: async (_asked: { turn: number }) => {
      const body = {
        ...(target ? {} : { name: name.trim() || (get ? suggested : "") }),
        ...(get ? { acme: { names, authority: authorityOf?.id, keyType } } : { certificate: chain, privateKey: key }),
        ...(acceptLost ? { acceptLostNames: true, generation: lost.generation } : {}),
      }
      return apiFetch<LBCertificate>(`/project/${pid}/certificates${target ? `/${target.id}` : ""}`, { method: target ? "PUT" : "POST", body })
    },
    onSuccess: (c, sent) => {
      if (get) toast.success(target ? `The portal gets certificate ${c.name} from now on` : `Certificate ${c.name} is being issued`)
      else if (!target) toast.success(`Certificate ${c.name} uploaded`)
      else if (c.generation && c.fingerprint === target.fingerprint && c.generation === target.generation)
        toast.success(`Certificate ${c.name} has these files already. Its load balancers are checked again`)
      else toast.success(`Certificate ${c.name} replaced`)
      for (const w of c.warnings ?? []) toast.warning(w)
      if (!target) qc.setQueryData<LBCertificate[]>(certificatesKey(pid), (all) => all && [c, ...all.filter((x) => x.id !== c.id)])
      void qc.invalidateQueries({ queryKey: certificatesKey(pid) })
      if (sent.turn !== turn.current) return
      onCreated?.(c)
      close()
    },
    onError: (e: Error, sent) => {
      const d = e instanceof ApiError ? (e.details as { lostNames?: string[]; generation?: number } | undefined) : undefined
      if (!d?.lostNames?.length) toast.error(e.message)
      else if (sent.turn === turn.current) { // also when the certificate changed meanwhile: the list is a new one to agree to
        setLost({ names: d.lostNames, generation: d.generation })
        setAcceptLost(false)
      }
    },
  })
  const readFile = (e: React.ChangeEvent<HTMLInputElement>, set: (v: string) => void) => {
    const f = e.target.files?.[0]
    if (f) void f.text().then((v) => { set(v); forget() })
  }

  const filled = get ? names.length > 0 && names.length <= MAX_NAMES && !!(target || name.trim() || suggested) : !!((target || name.trim()) && chain.trim() && key.trim())
  const title = mode === "replace" ? `Replace certificate ${target?.name}`
    : mode === "managed" ? (target?.acme ? `Change the names of ${target.name}` : `Let the portal renew ${target?.name}`)
      : authorities.length ? "New certificate" : "Upload certificate"

  const fields = (
    <div className="grid min-w-0 grid-cols-1 gap-3">
      {get && (
        <div className="grid gap-1">
          <Label htmlFor={namesId}>Domain names</Label>
          <Textarea id={namesId} rows={2} className="font-mono text-xs" value={text} aria-describedby={`${namesId}-help`} placeholder={"shop.example.org\n*.shop.example.org"}
            onChange={(e) => { setText(e.target.value); forget() }} onBlur={() => setAsked(names)} />
          <p id={`${namesId}-help`} className="text-xs text-muted-foreground">
            One on each line, at most {MAX_NAMES}. *.shop.example.org does not cover shop.example.org itself: add both, they are proved with one record.
            The names become public, in the <a className="underline" href="https://letsencrypt.org/docs/ct-logs/" target="_blank" rel="noreferrer">transparency logs</a>.
          </p>
          {addresses.length > 0 && <p className="text-xs">The portal gets certificates for domain names, not for {addresses.join(", ")}. A certificate for an address keeps being uploaded.</p>}
        </div>
      )}
      {/* Always there: a box that came when the field is left would move the button away under the click that left it. */}
      {get && (
        <div className="grid min-w-0 grid-cols-1 gap-2 rounded-lg border p-3" role="group" aria-label="DNS" data-testid="certificate-check">
          {names.length > MAX_NAMES ? <p className="text-sm text-warning-text">These are {names.length} names. A certificate holds at most {MAX_NAMES}.</p>
            : !checked ? <p className="text-sm text-muted-foreground">Leave the field above to see how each domain is proved.</p> : check.data?.length === 0 ? <p className="text-sm">Nothing to do.</p> : check.data ? (
            <TodoItems items={check.data} extra={(item) => <TokenWay item={item} provider={provider} hosts={certificateHosts(asked)} onDone={() => void check.refetch()} />} />
          ) : check.error ? <p role="alert" className="text-sm text-destructive-text">{check.error.message}</p>
            : <p className="text-sm text-muted-foreground">Looking up the domains…</p>}
          {checked && neededItems(check.data).some((i) => i.state !== "CONFLICT") && (
            <p className="text-xs text-muted-foreground">You need not wait: once you asked for the certificate, the portal looks again by itself until this is done.</p>
          )}
        </div>
      )}
      {!target && (
        <div className="grid gap-1">
          <Label htmlFor={nameId}>Name</Label>
          <Input id={nameId} value={name} maxLength={32} onChange={(e) => setName(e.target.value)} placeholder={(get && suggested) || "shop"} />
          <p className="text-xs text-muted-foreground">Lowercase letters, digits and dashes.{get && " Left empty, it is made from the first domain name."}</p>
        </div>
      )}
      {get && !target && !onCreated && (
        <p className="text-xs text-muted-foreground">To use it, add it on a TLS or HTTPS listener on the page of the load balancer. Behind another certificate it can be there while it is still being issued.</p>
      )}
      {get && <Advanced {...{ authorities, authority: authorityOf?.id ?? "", setAuthority, keyType, setKeyType }} />}
      {!get && (
        <>
          <div className="grid gap-1">
            <Label htmlFor={chainId}>Certificate chain</Label>
            <Textarea id={chainId} rows={6} className="font-mono text-xs" value={chain} onChange={(e) => { setChain(e.target.value); forget() }}
              placeholder={"-----BEGIN CERTIFICATE-----\n(your server's certificate)\n-----END CERTIFICATE-----\n-----BEGIN CERTIFICATE-----\n(the intermediate that signed it)\n-----END CERTIFICATE-----"} />
            <Input type="file" accept=".pem,.crt,.cer,.txt" aria-label="Certificate chain file" onChange={(e) => readFile(e, setChain)} />
            <p className="text-xs text-muted-foreground">Your server's certificate first, then each intermediate (fullchain.pem). At most 5 certificates.</p>
          </div>
          <div className="grid gap-1">
            <Label htmlFor={keyId}>Private key</Label>
            <Textarea id={keyId} rows={4} className="font-mono text-xs" value={key} onChange={(e) => { setKey(e.target.value); forget() }} placeholder={"-----BEGIN PRIVATE KEY-----\n…\n-----END PRIVATE KEY-----"} />
            <Input type="file" accept=".pem,.key,.txt" aria-label="Private key file" onChange={(e) => readFile(e, setKey)} />
            <p className="text-xs text-muted-foreground">RSA of 2048 bits or more, or ECDSA P-256 or P-384, without a passphrase.</p>
          </div>
        </>
      )}
      {lost.names.length > 0 && (
        <div className="grid gap-2 border border-warning bg-warning/10 p-3 text-sm text-warning-text" role="alert">
          <p>The new certificate is not valid for {lost.names.join(", ")}. Clients that ask for a name it does not have refuse the connection.</p>
          <Label className="flex items-center gap-2">
            <Checkbox checked={acceptLost} onCheckedChange={(v) => setAcceptLost(v === true)} /> Replace it all the same
          </Label>
        </div>
      )}
    </div>
  )

  return (
    <Dialog open onOpenChange={(o) => !o && close()}>
      <DialogContent className="max-h-[90vh] overflow-y-auto sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription>
            {get ? target
              ? "The certificate in use keeps serving until the new one is there. The listeners that use it stay as they are and get the new one by themselves."
              : "The portal gets the certificate and renews it by itself. You prove each domain once, with DNS."
              : `${target?.acme ? "With files of your own, the portal no longer renews this certificate. " : ""}${target ? "The listeners that use it stay as they are and get the new one within a minute or two. " : ""}PEM text. The private key is stored encrypted, goes only to your load balancers, and is never shown again: keep your own copy.`}
          </DialogDescription>
        </DialogHeader>
        {options.isLoading ? <Spinner /> : (
          <>
            {mode === "new" && authorities.length > 0 ? (
              <Tabs value={tab} onValueChange={(v) => { setTab(v); forget() }}>
                <TabsList>
                  <TabsTrigger value="get">Get certificate</TabsTrigger>
                  <TabsTrigger value="upload">Upload</TabsTrigger>
                </TabsList>
                <TabsContent value={tab} className="min-w-0">{fields}</TabsContent>
              </Tabs>
            ) : fields}
            <DialogFooter>
              <Button variant="outline" onClick={close}>Cancel</Button>
              {/* The press must not leave the names field: an answer before the release would turn it into the order. */}
              <Button onMouseDown={(e) => { if (!mayAsk) e.preventDefault() }} onClick={() => (mayAsk ? save.mutate({ turn: turn.current }) : lookUp())}
                disabled={!filled || (lost.names.length > 0 && !acceptLost) || save.isPending || (!mayAsk && check.isFetching)}>
                {!mayAsk ? (check.isFetching ? "Looking up…" : "Check the names") : get ? (save.isPending ? "Asking…" : target ? "Save" : "Get certificate") : save.isPending ? "Uploading…" : target ? "Replace" : "Upload"}
              </Button>
            </DialogFooter>
          </>
        )}
      </DialogContent>
    </Dialog>
  )
}

function Advanced({ authorities, authority, setAuthority, keyType, setKeyType }: {
  authorities: NonNullable<CertificateOptions["authorities"]>; authority: string; setAuthority: (v: string) => void; keyType: string; setKeyType: (v: string) => void
}) {
  const id = useId()
  return (
    <details className="text-sm">
      <summary className="w-fit cursor-pointer text-muted-foreground">Advanced</summary>
      <div className="mt-2 grid gap-3 sm:grid-cols-2">
        <div className="grid gap-1">
          <Label htmlFor={`${id}-authority`}>Authority</Label>
          <Select value={authority} onValueChange={setAuthority}>
            <SelectTrigger id={`${id}-authority`} className="w-full"><SelectValue /></SelectTrigger>
            <SelectContent>{authorities.map((a) => <SelectItem key={a.id} value={a.id}>{a.name}{a.public === false && ", not publicly trusted"}</SelectItem>)}</SelectContent>
          </Select>
        </div>
        <div className="grid gap-1">
          <Label htmlFor={`${id}-key`}>Key type</Label>
          <Select value={keyType} onValueChange={setKeyType}>
            <SelectTrigger id={`${id}-key`} className="w-full"><SelectValue /></SelectTrigger>
            <SelectContent>{KEY_TYPES.map(([v, label]) => <SelectItem key={v} value={v}>{label}</SelectItem>)}</SelectContent>
          </Select>
        </div>
      </div>
    </details>
  )
}
