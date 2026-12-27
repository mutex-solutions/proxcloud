import { useContext, useState } from "react"
import { LocationContext } from "@/lib/hooks"
import type { Location } from "@/lib/types"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"

// The switch remounts the page. Until then, only a deliberate choice (not a refresh that reorders
// providers) can change the destination of a form.
export function useProviderChoice(locations: Location[], allowWithoutSwitch = false) {
  const search = useContext(LocationContext)?.search ?? ""
  const choose = !!search || allowWithoutSwitch
  const providers = locations.filter((p) => p.serviceId && p.region && (!search || p.resourceTypes?.length))
  const [picked, setPicked] = useState<Location | undefined>(providers[0])
  if (choose && !picked && providers[0]) setPicked(providers[0])
  const selected = choose ? picked : providers[0]
  const scope = selected?.serviceId && selected.region ? { serviceId: selected.serviceId, region: selected.region } : undefined
  const picker = choose && providers.length > 1 && (
    <Select value={scope?.serviceId} onValueChange={(id) => setPicked(providers.find((p) => p.serviceId === id))}>
      <SelectTrigger aria-label="Provider"><SelectValue /></SelectTrigger>
      <SelectContent>
        {providers.map((p) => p.serviceId && (
          <SelectItem key={p.serviceId} value={p.serviceId}>
            {p.serviceName && p.serviceName !== p.serviceId ? `${p.serviceName} (${p.serviceId})` : p.serviceId}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  )
  return { scope, picker, search }
}
