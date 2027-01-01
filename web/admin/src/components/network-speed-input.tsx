import { Input } from "@/components/ui/input"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { SPEED_ERROR, draftMbps, type SpeedDraft } from "@/lib/network-speed"

// A speed and its unit. The caller labels the number through id. Text, not type="number": that one reads back as empty
// while it holds something that is no number, and empty means no limit.
export function NetworkSpeedInput({ id, value, onChange, hint }: {
  id: string; value: SpeedDraft; onChange: (v: SpeedDraft) => void; hint?: string
}) {
  const invalid = draftMbps(value) === undefined
  return (
    <div className="grid gap-2">
      <div className="flex gap-2">
        <Input id={id} inputMode="decimal" autoComplete="off" className="min-w-0 flex-1" value={value.amount} aria-invalid={invalid}
          aria-describedby={invalid ? `${id}-error` : hint ? `${id}-hint` : undefined} onChange={(e) => onChange({ ...value, amount: e.target.value })} />
        <Select value={value.unit} onValueChange={(unit) => onChange({ ...value, unit: unit as SpeedDraft["unit"] })}>
          <SelectTrigger aria-label="Unit of the network speed" className="w-28"><SelectValue /></SelectTrigger>
          <SelectContent>
            <SelectItem value="Mbps">Mbps</SelectItem>
            <SelectItem value="Gbps">Gbps</SelectItem>
          </SelectContent>
        </Select>
      </div>
      {invalid ? <p id={`${id}-error`} role="alert" className="text-xs text-destructive-text">{SPEED_ERROR}</p>
        : hint ? <p id={`${id}-hint`} className="text-xs text-muted-foreground">{hint}</p> : null}
    </div>
  )
}
