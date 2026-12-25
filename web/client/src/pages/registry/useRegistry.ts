import { useQuery } from "@tanstack/react-query"
import { apiFetch } from "@/lib/api"
import type { Registry } from "@/lib/types"

// The registry reads the token only. Docker wants a user name and asks for the password, so the token stays out of the
// shell's history.
export const loginCommand = (host: string) => `docker login ${host} --username token`

export function useRegistry(pid: string, enabled = true) {
  return useQuery({
    queryKey: ["registry", pid, "info"],
    queryFn: () => apiFetch<Registry>(`/project/${pid}/registry`),
    enabled: !!pid && enabled,
  })
}

// The repository and tag of an image of this project in its registry; undefined for any other image. The host is read as
// the API reads it: in any case, and with the port of HTTPS or without.
export function ownImage(registry: Registry, image: string): { repository: string; tag: string } | undefined {
  const [host, ...rest] = image.trim().split("/")
  if (host.toLowerCase().replace(/:443$/, "") !== registry.host || rest.length < 2 || rest[0] !== registry.prefix) return undefined
  const [repository, tag = ""] = rest.slice(1).join("/").split("@")[0].split(":")
  return { repository, tag }
}
