import type { ProjectService } from '@/lib/types'

// Never substitute a region label, an unattached provider, or the first available compute service.
export function vaultBindings(services: ProjectService[]) {
  return services.flatMap(s => {
    const place = services.find(p => p.provider === 'proxmox' && p.id === s.location && p.status !== 'DISABLED')
    return s.provider === 'vault' && s.status !== 'DISABLED' && s.id && s.location && place
      ? [{id: s.id, location: s.location, label: `${place.name || place.id} · ${s.name || s.id}`}] : []
  })
}
