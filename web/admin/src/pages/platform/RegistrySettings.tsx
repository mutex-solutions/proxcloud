// RegistrySettings.tsx: the container registry in the platform settings (spec.registry). Controlled, like
// ManagedS3Settings: the settings step owns the value, the problems and the save. The Cloudflare token and the certificate
// go to their own endpoints (onToken, onCert), never through the form.
import { Link } from "react-router-dom"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
import { Label } from "@/components/ui/label"
import { Textarea } from "@/components/ui/textarea"
import { fmtDate } from "@/lib/format"
import { errMsg } from "@/pages/setup/shared"
import { CertificateUpload, Field, IssuerFields, WriteOnlyToken } from "./ManagedS3Settings"
import type { Installation, Problem } from "./model"
import { TOKEN_ORDER, priceOK, perHour, priceShown, registryFixed, ruleText, type PlanRule, type RegistryForm, type RegistryPrice, type RegistryTLSMode } from "./registryForm"

const PLANS = <Link to="/system/price-plans" className="underline underline-offset-4">Price plans</Link>
const TLS: [RegistryTLSMode, string, string][] = [
  ["acme-dns-cloudflare", "Renewed by itself", "Let's Encrypt over a DNS zone at Cloudflare. It works for a private address too."],
  ["issuer", "Existing issuer", "choose an issuer on the platform cluster that issues publicly trusted certificates."],
  ["upload", "Yours", "a publicly trusted certificate for the registry's name. You upload each renewal, and the next apply serves it; the Check warns 30 days before it ends."],
]

// unavailable: why this release cannot build a registry, by what the API answered. Then there is the switch and nothing
// else, also where a block that is off was saved: a save sends it back as it is.
export function RegistrySettings({ value, onChange, installation, unavailable, issuerOffered, site, problems, canManage, price, onToken, onCert }: {
  value: RegistryForm; onChange: (v: RegistryForm) => void; installation?: Installation; unavailable?: string; issuerOffered: boolean; site: string; problems: Problem[]; canManage: boolean
  price: { info?: RegistryPrice; loading: boolean; error: unknown; onRetry: () => void }
  onToken?: (token: string) => Promise<void>; onCert?: (certificate: string, privateKey: string) => Promise<void>
}) {
  const stored = installation?.spec.registry
  const fixed = registryFixed(installation?.status)
  const set = (next: Partial<RegistryForm>) => onChange({ ...value, ...next })
  const host = value.host.trim().toLowerCase()
  const cert = installation?.certificates?.registry
  const own = installation?.registryAcme?.stored, gateways = installation?.storeAcme?.stored
  const caProblem = problems.find((p) => p.field === "registry-ca"), tlsProblem = problems.find((p) => p.field === "registry-tls")
  const field = (id: string, key: "host" | "address" | "sizeGiB" | "quotaGiB" | "portalURL" | "acmeEmail" | "imageReportClaim", label: string, hint: string, extra: { placeholder?: string; locked?: boolean; inputMode?: "numeric" } = {}) => (
    <Field id={id} label={label} hint={hint} problems={problems} value={value[key]} onChange={(v) => set({ [key]: v })} readOnly={!canManage || extra.locked} placeholder={extra.placeholder} inputMode={extra.inputMode} />
  )
  const hint = fixed.on ? "A run has begun to build the registry. This release does not switch one off: its volume holds the images." : unavailable
  return (
    <form className="grid gap-4" aria-label="Container registry settings" onSubmit={(e) => e.preventDefault()}>
      <p className="text-sm text-muted-foreground">
        Optional. A private place for each project&apos;s container images, on a disk of its own. Nothing is built, and customers see nothing, while it is off.
      </p>
      <div className="grid gap-1">
        <span className="flex items-center gap-2">
          <Checkbox id="registry-enabled" checked={value.enabled} disabled={!canManage || fixed.on || (!!unavailable && !value.enabled)} aria-describedby={hint ? "registry-enabled-hint" : undefined}
            onCheckedChange={(on) => set({ enabled: on === true, ...(on === true && !value.host && site ? { host: `registry.${site}` } : {}) })} />
          <Label htmlFor="registry-enabled" className="font-normal">Offer a container registry</Label>
        </span>
        {hint ? <p id="registry-enabled-hint" className="text-xs text-muted-foreground">{hint}</p> : null}
      </div>
      {unavailable && !stored?.enabled ? null : (
        <details open={value.enabled || !!stored}>
          <summary className="cursor-pointer text-sm">Settings of the registry</summary>
          <fieldset className="mt-3 grid min-w-0 gap-4">
            <legend className="sr-only">Settings of the registry</legend>
            <p className="text-sm">
              It needs one free address, one DNS name, a publicly trusted certificate and 512 MiB of memory on each system machine. The images have no copy outside
              the host. Once it is built, its name, address and size stay as they are, and it cannot be switched off.
            </p>
            <div className="grid gap-4 sm:grid-cols-2">
              {field("registry-host", "host", "Registry name", "Its DNS name. Every image name begins with it, so choose it for good.", { placeholder: `registry.${site || "example.org"}`, locked: fixed.name })}
              {field("registry-address", "address", "Registry address", "One free address of the load balancer range. Point the name at it in your DNS.", { placeholder: "10.90.0.145", locked: fixed.name })}
              {field("registry-size", "sizeGiB", "Registry size (GiB)", fixed.size ? "The volume is there, and this release does not change its size." : "The volume for the images of all projects, on the boot store.", { placeholder: "200", locked: fixed.size, inputMode: "numeric" })}
              {field("registry-quota", "quotaGiB", "Quota of a project (GiB)", "What one project may store, the same for all. At most half the size. It can change later.", { inputMode: "numeric" })}
            </div>
            {field("registry-reports", "imageReportClaim", "Image report claim (optional)", "After the registry is built, enter the name of an existing claim in the registry namespace. Use only trusted reports, never registry-data. Requires chart 0.3.0 or newer. Applying this change restarts the registry.")}
            <fieldset className="grid gap-2 text-sm" disabled={!canManage}>
              <legend className="mb-1 font-medium">Pull-through mirrors</legend>
              <label className="flex items-center gap-2">
                <Checkbox checked={!!value.mirrors?.enabled} onCheckedChange={(on) => set({ mirrors: { ...value.mirrors, enabled: on === true } })} />
                Enable a separate worker with outbound HTTPS access on port 443
              </label>
              {value.mirrors?.enabled && <>
                <p className="text-xs text-muted-foreground">Requires registry chart 0.3.0 or newer. Docker prohibits mirroring for an unauthorized commercial service. Review its terms before selecting Docker Hub. Shared addresses may encounter abuse limits even with a login.</p>
                {([ ["docker", "Docker Hub"], ["github", "GitHub (ghcr.io)"], ["quay", "Quay"], ["kubernetes", "registry.k8s.io (requires anonymous pulls)"], ["anyPublic", "Other public registry hosts"], ["anonymous", "Allow anonymous pulls"] ] as const).map(([key, label]) => (
                  <label key={key} className="flex items-center gap-2">
                    <Checkbox checked={!!value.mirrors?.[key]} onCheckedChange={(on) => set({ mirrors: { ...value.mirrors, [key]: on === true } })} />{label}
                  </label>
                ))}
                <label>Mirrors per project <input className="ml-2 w-20 border p-1" type="number" min={1} max={20} value={value.mirrors.max || 5} onChange={(e) => set({ mirrors: { ...value.mirrors, max: Number(e.target.value) } })} /></label>
              </>}
            </fieldset>
            <fieldset className="grid content-start gap-1.5" aria-describedby={tlsProblem ? "registry-tls-error" : undefined}>
              <legend className="mb-1.5 text-sm font-medium">Certificate of the registry</legend>
              {TLS.filter(([mode]) => mode !== "issuer" || issuerOffered || value.tlsMode === mode).map(([mode, title, body]) => (
                <label key={mode} className="flex items-start gap-2 text-sm">
                  <input type="radio" name="pf-registry-tls" className="mt-1" checked={value.tlsMode === mode} disabled={!canManage} onChange={() => set({ tlsMode: mode })} />
                  <span><span className="font-medium">{title}:</span> {body}</span>
                </label>
              ))}
              <p className="text-xs text-muted-foreground">Every client that pulls images must trust the certificate. The portal rejects uploads signed by a private CA.</p>
              {tlsProblem ? <p id="registry-tls-error" role="alert" className="text-xs text-destructive">{tlsProblem.message}</p> : null}
            </fieldset>
            {value.tlsMode === "issuer" ? (
              <IssuerFields id="registry" issuer={value.issuerRef} onChange={(issuerRef) => set({ issuerRef })} readOnly={!canManage} problems={problems} />
            ) : value.tlsMode === "upload" ? (
              <div className="grid gap-2 text-sm">
                <p aria-label="Stored registry certificate">
                  {cert ? <>Stored: <span className="font-mono">{cert.dnsNames.join(", ")}</span>, issued by {cert.issuer}, valid until {fmtDate(cert.notAfter)}.</> : "No certificate for the registry is stored yet."}
                </p>
                {host && stored?.host === host
                  ? <CertificateUpload id="registry" title="Upload a registry certificate" readOnly={!canManage} onCert={onCert} />
                  : <p>The certificate comes before the registry: enter the name, leave the registry off and save. Then upload the certificate here, switch the registry on and save again.</p>}
              </div>
            ) : (
              <div className="grid gap-4">
                {field("registry-email", "acmeEmail", "Contact email of the registry", "For the account at Let's Encrypt.", { placeholder: "ops@example.org" })}
                <WriteOnlyToken id="registry" stored={own} readOnly={!canManage} onToken={onToken}
                  note={own ? undefined : gateways ? "The Cloudflare token of the S3 gateway is used. Enter one here only when that one does not reach the zone of the registry's name." : undefined} />
                {installation ? null : <p className="text-xs text-muted-foreground">A token is stored for a saved installation. {TOKEN_ORDER}</p>}
              </div>
            )}
            <div className="grid gap-4 sm:grid-cols-2">
              {field("registry-portal", "portalURL", "Portal URL of the registry (optional)", "Where the registry reaches this ProxCloud's API over HTTPS. Empty: the save fills in this API's own address.")}
              <div className="grid content-start gap-1.5">
                <Label htmlFor="registry-ca">Portal CA of the registry (PEM, optional)</Label>
                <Textarea id="registry-ca" className="min-h-16 font-mono text-xs" value={value.portalCA} onChange={(e) => set({ portalCA: e.target.value })} disabled={!canManage} autoComplete="off"
                  placeholder="-----BEGIN CERTIFICATE-----" aria-invalid={caProblem ? true : undefined} aria-describedby={caProblem ? "registry-ca-hint registry-ca-error" : "registry-ca-hint"} />
                <p id="registry-ca-hint" className="text-xs text-muted-foreground">The certificate that signed the portal&apos;s. Empty: the portal&apos;s certificate is publicly trusted.</p>
                {caProblem ? <p id="registry-ca-error" className="text-xs text-destructive">{caProblem.message}</p> : null}
              </div>
            </div>
            {value.enabled ? <Price value={value} onChange={(price) => set({ price })} turnsOn={!stored?.enabled} problems={problems} canManage={canManage} {...price} /> : null}
          </fieldset>
        </details>
      )}
    </form>
  )
}

// The price per GB-month. One that is there is shown and kept: it is changed under Price plans, where its rule is.
function Price({ value, onChange, turnsOn, info, loading, error, onRetry, problems, canManage }: {
  value: RegistryForm; onChange: (price: string) => void; turnsOn: boolean; info?: RegistryPrice; loading: boolean; error: unknown; onRetry: () => void; problems: Problem[]; canManage: boolean
}) {
  if (loading) return <p className="text-sm text-muted-foreground" role="status">Reading the price plans…</p>
  if (!info) {
    return (
      <div className="grid justify-items-start gap-2 text-sm">
        <p className="text-destructive-text" role="alert">The price plans were not read ({errMsg(error)}), so it is not known what customers pay for the registry. {turnsOn ? "It can be switched on once they are read." : "Settings other than the price can be saved."}</p>
        <Button type="button" variant="outline" size="sm" onClick={onRetry}>Read the price plans again</Button>
      </div>
    )
  }
  const list = (rules: PlanRule[]) => <ul className="list-disc pl-5">{rules.map((r, i) => <li key={i}>{ruleText(r, info.currency)}: the rule “{r.name}” of the plan “{r.planName}”</li>)}</ul>
  const shown = priceShown(value, turnsOn, info)
  return (
    <div className="grid gap-3">
      {info.rules.length ? (
        <div className="grid gap-1 text-sm" role="group" aria-label="Price of the registry">
          <p>{info.rules.length === 1 ? "Price:" : `${info.rules.length} rules price the registry. All that match are charged, one on top of the other:`}</p>
          {list(info.rules)}
          <p>A save keeps {info.rules.length === 1 ? "it" : "them"}. Change {info.rules.length === 1 ? "it" : "them"} under {PLANS}.</p>
        </div>
      ) : info.planId ? (
        <Field id="registry-price" label={`Price per GB-month${info.currency ? ` (${info.currency})` : ""}`} problems={problems} value={shown} onChange={onChange} readOnly={!canManage}
          hint={`${priceOK(shown) ? `Saved with the settings as ${perHour(shown)} per GB-hour in the plan “${info.planName}”.` : `Goes into the plan “${info.planName}” with the settings.`} ${turnsOn ? "0 gives the storage away." : "There is no public rate now. One entered here counts from now on."}`} />
      ) : (
        <p className="text-sm" aria-label="Price of the registry">
          There is no public rate: no enabled public price plan covers the registry. To set one here, first add a public plan under {PLANS}; a new one covers every provider.
        </p>
      )}
      {info.own.length ? <div className="grid gap-1 text-sm" role="group" aria-label="Prices of single customers"><p>Assigned rates add to public rates unless the billing profile excludes public plans:</p>{list(info.own)}</div> : null}
    </div>
  )
}
