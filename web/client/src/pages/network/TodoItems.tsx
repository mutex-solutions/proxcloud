// To-do items: what the portal cannot do itself, each with the exact record to copy. It looks again until they are right.
import type { ReactNode } from "react"
import { CircleAlert, CircleCheck } from "lucide-react"
import { Snippet } from "@/pages/platform/SandboxApiKeys"
import type { TodoItem } from "./certificates"

const Values = ({ item }: { item: TodoItem }) => item.values?.map((v, i) => (
  <div key={i} className="grid min-w-0 grid-cols-1 gap-1">
    <span className="text-xs text-muted-foreground">{v.label}</span>
    <Snippet label={v.label} text={v.value} />
  </div>
))

export function TodoItems({ items, extra }: { items: TodoItem[]; extra?: (item: TodoItem) => ReactNode }) {
  return (
    <ul className="grid min-w-0 grid-cols-1 gap-3">
      {items.map((item) => {
        const ready = item.state === "READY"
        const optional = !ready && item.required === false
        const Icon = ready ? CircleCheck : CircleAlert
        return (
          <li key={item.id} className="grid min-w-0 grid-cols-[auto_minmax(0,1fr)] gap-x-2 gap-y-2 text-sm">
            <Icon className={ready ? "mt-0.5 size-4 text-success-text" : optional ? "mt-0.5 size-4 text-muted-foreground" : "mt-0.5 size-4 text-warning-text"} aria-hidden="true" />
            <div className="grid min-w-0 grid-cols-1 gap-2">
              <div>
                <p className="font-medium wrap-anywhere">{item.title}{optional && <span className="font-normal text-muted-foreground"> (optional)</span>}</p>
                {item.message && <p className="text-muted-foreground wrap-anywhere">{item.message}</p>}
              </div>
              {!ready && item.kind !== "cname" && extra?.(item)}
              {item.kind === "dns-token" ? !!item.values?.length && (
                <details>
                  <summary className="w-fit cursor-pointer text-muted-foreground">Do without the token: one CNAME record</summary>
                  <div className="mt-2 grid min-w-0 grid-cols-1 gap-2"><Values item={item} /></div>
                </details>
              ) : !ready && <Values item={item} />}
              {!ready && item.kind === "cname" && extra?.(item) /* the record comes first: it is the shorter way */}
            </div>
          </li>
        )
      })}
    </ul>
  )
}
