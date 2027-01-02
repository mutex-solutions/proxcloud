import { shownFields, type AppField, type AppOffer, type AppProblem } from "@/pages/platform/apps/apps"
import type { TodoItem } from "@/pages/network/certificates"

const direct = { key: "outgoing", equals: "direct" }
const relay = { key: "outgoing", equals: "relay" }
const form: AppField[] = [
  { key: "domain", type: "domain", label: "Domain", required: true, fixed: true },
  { key: "mailbox", type: "text", label: "First mailbox", help: "The part before the @. This person is also the administrator.", default: "admin", required: true, fixed: true },
  { key: "outgoing", type: "choice", label: "Outgoing mail", help: "Sent directly it needs the consent of your operator. The app asks for it.", default: "direct", options: ["direct", "relay"] },
  { key: "relayHost", type: "text", label: "Relay", required: true, showIf: relay },
  { key: "relayPort", type: "choice", label: "Port of the relay", default: "587", options: ["587", "2525"], showIf: relay },
  { key: "relayUser", type: "text", label: "User at the relay", required: true, showIf: relay },
  { key: "relayPassword", type: "secret", label: "Password at the relay", required: true, showIf: relay },
  { key: "relaySpf", type: "text", label: "SPF entry of the relay", help: "Your relay names it, such as include:spf.relay.example", required: true, showIf: relay },
  { key: "mxHost", type: "hostname", label: "Name of the mail gateway", default: "mx.${form.domain}", required: true, fixed: true, advanced: true },
  { key: "webHost", type: "hostname", label: "Name of the webmail", default: "mail.${form.domain}", required: true, fixed: true, advanced: true },
  { key: "dmarc", type: "choice", label: "DMARC policy", default: "none", options: ["none", "quarantine", "reject"], advanced: true },
  { key: "accept", type: "text", label: "Always accept mail from", help: "Addresses or domains with a space between them", advanced: true },
  { key: "subscriptionKey", type: "secret", label: "Proxmox subscription key", help: "Without a key the free repository is used. Proxmox does not recommend that one for production.", advanced: true },
]

export const mailOffer: AppOffer = {
  name: "mail", version: "1.0.0", title: "Mail server", summary: "Mailboxes and webmail for your domain, with a filtering gateway in front.", stability: "preview",
  form, cloudNameField: "", locations: [{ serviceId: "svc-proxmox-1", ready: true, why: "" }],
  roles: [
    { name: "mailbox", public: true, certificate: true, size: { vcpu: 2, memoryMiB: 4096, diskGiB: 40 } },
    { name: "gateway", public: true, certificate: true, size: { vcpu: 2, memoryMiB: 4096, diskGiB: 20 } },
  ],
  dns: [
    { name: "${form.mxHost}", type: "A", value: "${role.gateway.publicIp}" },
    { name: "${form.webHost}", type: "A", value: "${role.mailbox.publicIp}" },
    { name: "${form.domain}", type: "TXT", value: "v=spf1 ip4:${role.gateway.publicIp} ~all", showIf: direct },
    { name: "${form.domain}", type: "TXT", value: "v=spf1 ${form.relaySpf} ~all", showIf: relay },
    { name: "pxc${app.id}._domainkey.${form.domain}", type: "TXT", value: "v=DKIM1; k=rsa; p=${generated.dkim.public}" },
    { name: "_dmarc.${form.domain}", type: "TXT", value: "v=DMARC1; p=${form.dmarc}; rua=mailto:postmaster@${form.domain}" },
    { name: "${form.domain}", type: "MX", value: "10 ${form.mxHost}." },
  ],
}

export function mailProblems(values: Record<string, unknown>, hasRelayPassword: boolean): AppProblem[] {
  const problems = shownFields(form, values).filter((f) => f.required && !f.value && !(f.key === "relayPassword" && hasRelayPassword))
    .map((f) => ({ field: f.key, message: "This field is required" }))
  if (values.domain === "current.example.org" && (values.mxHost ?? "mx.current.example.org") === "mx.current.example.org") {
    problems.push({ field: "mxHost", message: "Mail for current.example.org goes to mx.current.example.org today. Choose another name for the gateway under Advanced" })
  }
  return problems
}

const IP = "203.0.113.54"
export function mailRecords(values: Record<string, unknown>, replace: Record<string, string[]> = {}, ready = false): TodoItem[] {
  if (!values.domain) return []
  const domain = String(values.domain)
  const gateway = values.mxHost ?? `mx.${domain}`
  const spf = values.outgoing === "relay" ? values.relaySpf : `ip4:${IP}`
  const items = [
    { id: "mx", type: "MX", title: `MX record ${domain}`, value: `10 ${gateway}.`, old: "10 old-mail.example.net." },
    { id: "spf", type: "TXT", title: `SPF record ${domain}`, value: `v=spf1 ${spf} ~all`, old: "v=spf1 -all" },
  ]
  return items.map(({ id, type, title, value, old }) => {
    const conflict = domain === "cutover.example.org" && !replace[id]
    return {
      id, title, kind: "dns", state: conflict ? "CONFLICT" : ready || domain.endsWith(".example.org") ? "READY" : "WAITING",
      message: conflict ? "A different record stands here now." : undefined,
      values: [{ label: "Name", value: domain }, { label: "Type", value: type }, { label: "Value", value }, ...(conflict ? [{ label: "There now", value: old }] : [])],
      ...(conflict ? { replace: [old] } : {}),
    }
  })
}

export type MailGrant = "ASKED" | "REFUSED" | "ALLOWED"
const messages: Record<MailGrant, string> = {
  ASKED: "Waiting for your operator. The gateway sends a notice after 4 hours and returns queued mail after 5 days.",
  REFUSED: "Your operator refused direct sending: This site needs a relay. Choose a relay in Settings.",
  ALLOWED: "Your operator allowed direct sending.",
}
export const mailTodo = (gateway: string, grant: MailGrant, ptrReady: boolean): TodoItem[] => [
  { id: "outbound-mail", kind: "outbound-mail", title: "Outgoing mail", state: grant === "ALLOWED" ? "READY" : grant === "REFUSED" ? "ERROR" : "WAITING", message: messages[grant] },
  { id: "ptr", kind: "ptr", title: "Reverse name", state: ptrReady ? "READY" : "WAITING", message: ptrReady ? "The reverse name matches." : "Ask your operator to set the reverse name.",
    values: [{ label: "Address", value: IP }, { label: "Reverse name", value: gateway }] },
]
