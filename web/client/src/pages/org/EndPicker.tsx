import { useId, useState } from "react"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import type { End } from "./access"

// When a token or an access grant ends: one of the choices, or a date.
export function EndPicker({ label, dateLabel, choices, end, onChange, disabled }: {
  label: string; dateLabel: string; choices: [value: string, label: string][]; end: End; onChange: (end: End) => void; disabled: boolean
}) {
  const id = useId()
  const [today] = useState(() => new Date().toISOString().slice(0, 10))
  return (
    <div className="grid gap-2">
      <Label htmlFor={`${id}-days`}>{label}</Label>
      <Select value={end.choice} onValueChange={(choice) => onChange({ ...end, choice })} disabled={disabled}>
        <SelectTrigger id={`${id}-days`} className="w-full"><SelectValue placeholder="Choose when it ends" /></SelectTrigger>
        <SelectContent>
          {choices.map(([value, text]) => <SelectItem key={value} value={value}>{text}</SelectItem>)}
          <SelectItem value="date">Choose a date</SelectItem>
        </SelectContent>
      </Select>
      {end.choice === "date" && (
        <>
          <Label htmlFor={`${id}-date`}>{dateLabel}</Label>
          <Input id={`${id}-date`} type="date" required disabled={disabled} min={today} value={end.date} onChange={(e) => onChange({ ...end, date: e.target.value })} />
        </>
      )}
    </div>
  )
}
