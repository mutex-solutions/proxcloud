import { useQuery } from "@tanstack/react-query"
import { useProviderChoice } from "@/components/provider-choice"
import { useCursorList, useLocations, useProject, useProjectServices } from "@/lib/hooks"
import { apiFetch, type CloudScope } from "@/lib/api"
import type { CloudResource, Registry, RegistryLifecycleState, RegistryTag } from "@/lib/types"
import { useAuth } from "@/lib/auth"
import { useOrg } from "@/pages/org/useOrg"

// The server enforces the right. Hide management controls from readers.
export function useManageRegistry(pid: string) {
  const sub = useAuth().user?.profile.sub
  const { project } = useProject(pid)
  const { org } = useOrg(pid)
  const owner = project?.memberships?.some((m) => m.sub === sub && m.role === "OWNER")
  return owner || (org?.currentUserPermissions ?? []).some((p) => p === "*" || p === "project:*" || p === "project:cloud_resource:*" || p === "project:cloud_resource:manage")
}

// The registry reads the token only. Docker wants a user name and asks for the password, so the token stays out of the
// shell's history.
export const loginCommand = (host: string) => `docker login ${host} --username token`

export function useRegistry(pid: string, enabled = true) {
  const registries = useLocations(pid, { retryOnMount: false }).data?.filter((p) => p.resourceTypes?.includes("REGISTRY")) ?? []
  // Disabled registries are still attached but missing from resource-types.
  const attached = useProjectServices(pid).data?.filter((s) => s.provider === "registry") ?? []
  const several = registries.length > 1 || attached.length > 1
  const { search, scope, picker } = useProviderChoice(registries, several)
  const cloud = search || several ? scope : undefined
  const target = { cloud, search, key: search || cloud ? [cloud?.serviceId, search] : [] }
  const info = useRegistryInfo(pid, target, enabled)
  return { ...info, target, picker }
}

export type RegistryTarget = { cloud?: CloudScope; search: string; key: (string | undefined)[] }

export function useRegistryClusters(pid: string) {
  // Any cluster in the project can pull from the selected registry; don't send the registry's location.
  return useQuery({
    queryKey: ["cloud", pid, "KUBERNETES_CLUSTER"],
    queryFn: () => apiFetch<CloudResource[]>(`/project/${pid}/resource?type=KUBERNETES_CLUSTER`, { method: "POST" }),
  })
}

export function useRegistryInfo(pid: string, { cloud, search, key }: RegistryTarget, enabled = true) {
  return useQuery({
    queryKey: ["registry", pid, "info", ...key],
    queryFn: () => apiFetch<Registry>(`/project/${pid}/registry${search}`, { cloud }),
    enabled: !!pid && enabled,
  })
}

export function useRepositories(pid: string, { cloud, search }: RegistryTarget) {
  return useCursorList<string>(["registry", pid, "repositories", ...(cloud ? [cloud.serviceId] : [])],
    `/project/${pid}/registry/repositories${search}`, { cloud, location: search })
}

export function useTags(pid: string, { cloud, search, key }: RegistryTarget, repository: string, enabled = true) {
  return useQuery({
    queryKey: ["registry", pid, "tags", repository, ...key],
    queryFn: () => apiFetch<RegistryTag[]>(`/project/${pid}/registry/tags?repository=${encodeURIComponent(repository)}${search.replace("?", "&")}`, { cloud }),
    enabled,
  })
}

// GET lifecycle: the document, its revision, the next run, the history start and the last run in short.
export function useLifecycle(pid: string, { cloud, search, key }: RegistryTarget) {
  return useQuery({
    queryKey: ["registry", pid, "lifecycle", ...key],
    queryFn: () => apiFetch<RegistryLifecycleState>(`/project/${pid}/registry/lifecycle${search}`, { cloud }),
    enabled: !!pid,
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
