// metalApi.ts: what the tabs of the physical servers page share besides components (metalCommon.tsx).
import type { ReactNode } from "react"
import { apiFetchEnvelope, type Envelope, type ReqOpts } from "@/lib/api"

// One change: its form, and the request that the form makes.
export type Step = {
  title: string; text?: string; action: string; danger?: boolean; fields?: ReactNode
  request: (value: (name: string) => string) => ReqOpts & { path: string }
}

export type Fact = [string, ReactNode]

export const base = "/admin/metal"
export const field = "grid min-w-0 gap-2"

export async function readAll<T>(path: string): Promise<T[]> {
  const rows: T[] = []
  for (let marker = ""; ;) {
    const page: Envelope<T[]> & { next_marker?: string } =
      await apiFetchEnvelope<T[]>(`${base}${path}?limit=500${marker && `&marker=${encodeURIComponent(marker)}`}`)
    rows.push(...(page.data ?? []))
    if (!page.next_marker) return rows
    marker = page.next_marker
  }
}
