// A network speed in a form: what the operator types and its unit. The API takes whole Mbps; 1 Gbps = 1000 Mbps.
export type SpeedDraft = { amount: string; unit: "Mbps" | "Gbps" }

export const SPEED_ERROR = "Enter a speed from 1 Mbps to 100 Gbps, in whole Mbps."

// From 1 Gbps on, whole Gbps and tenths open as Gbps; every other number as Mbps. 0 and a speed never set open empty.
export function speedDraft(mbps?: number): SpeedDraft {
  if (!mbps) return { amount: "", unit: "Mbps" }
  return mbps >= 1000 && mbps % 100 === 0 ? { amount: String(mbps / 1000), unit: "Gbps" } : { amount: String(mbps), unit: "Mbps" }
}

// The draft in Mbps: null when nothing is entered, undefined when it is no speed the API takes.
export function draftMbps({ amount, unit }: SpeedDraft): number | null | undefined {
  const text = amount.trim()
  if (!text) return null
  if (!/^\d+(\.\d+)?$/.test(text)) return undefined
  const [whole, fraction = ""] = text.split(".")
  const decimals = fraction.replace(/0+$/, "")
  const places = unit === "Gbps" ? 3 : 0
  if (decimals.length > places) return undefined
  const mbps = Number(whole + decimals.padEnd(places, "0"))
  return mbps >= 1 && mbps <= 100_000 ? mbps : undefined
}
