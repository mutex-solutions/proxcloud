// "From my registry" in the form of a function: a repository and a tag of the project's container registry, written into
// the image field as the reference a pull uses.
import { useId, useState } from "react"
import { useQuery } from "@tanstack/react-query"

import { Button } from "@/components/ui/button"
import { Label } from "@/components/ui/label"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import { apiFetch } from "@/lib/api"
import { useCursorList } from "@/lib/hooks"
import type { Registry, RegistryTag } from "@/lib/types"
import { LoadError } from "./RegistryTokens"
import { ownImage } from "./useRegistry"

export function ImagePicker({ pid, registry, image, onPick }: { pid: string; registry: Registry; image: string; onPick: (image: string) => void }) {
  const id = useId()
  const named = ownImage(registry, image)
  const [picked, setPicked] = useState<string>()
  const [deployed] = useState(named?.repository) // what the dialog opened with, on whatever page of the list it is
  // A name that is typed into the image field shows here too, until a repository is chosen for another one.
  const repository = picked ?? named?.repository ?? ""
  const repositories = useCursorList<string>(["registry", pid, "repositories"], `/project/${pid}/registry/repositories`)
  const names = repositories.rows.includes(repository) || !repository ? repositories.rows : [repository, ...repositories.rows]
  const tags = useQuery({
    queryKey: ["registry", pid, "tags", repository],
    queryFn: () => apiFetch<RegistryTag[]>(`/project/${pid}/registry/tags?repository=${encodeURIComponent(repository)}`),
    enabled: !!repository && (repository === deployed || repositories.rows.includes(repository)),
  })
  // The platform's own tags name images of deployments: a rollback is the way to those.
  const choices = (tags.data ?? []).filter((t) => !t.name.startsWith("proxcloud-"))
  // Not while the image has a digest: choosing the same tag again takes the image it names now.
  const tag = !image.includes("@") && named?.repository === repository && choices.some((t) => t.name === named.tag) ? named.tag : ""
  return (
    <fieldset className="grid gap-2">
      <legend className="mb-2 text-sm font-medium">From my registry</legend>
      <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
        <div className="grid min-w-0 gap-2">
          <Label htmlFor={`${id}-repository`} className="text-xs">Repository</Label>
          <Select value={repository} onValueChange={setPicked} disabled={!names.length}>
            <SelectTrigger id={`${id}-repository`} className="w-full min-w-0">
              <SelectValue placeholder={repositories.isPending ? "Loading…" : names.length ? "Choose a repository" : "No images yet"} />
            </SelectTrigger>
            <SelectContent>{names.map((n) => <SelectItem key={n} value={n}>{n}</SelectItem>)}</SelectContent>
          </Select>
        </div>
        <div className="grid min-w-0 gap-2">
          <Label htmlFor={`${id}-tag`} className="text-xs">Tag</Label>
          <Select value={tag} onValueChange={(t) => onPick(`${registry.host}/${registry.prefix}/${repository}:${t}`)} disabled={!choices.length}>
            <SelectTrigger id={`${id}-tag`} className="w-full min-w-0">
              <SelectValue placeholder={!repository ? "Choose a repository first" : tags.isFetching ? "Loading…" : choices.length ? "Choose a tag" : "No tags"} />
            </SelectTrigger>
            <SelectContent>{choices.map((t) => <SelectItem key={t.name} value={t.name}>{t.name}</SelectItem>)}</SelectContent>
          </Select>
        </div>
      </div>
      {repositories.hasNextPage && (
        <Button type="button" variant="outline" size="sm" className="justify-self-start" disabled={repositories.isFetchingNextPage} onClick={() => void repositories.fetchNextPage()}>
          {repositories.isFetchingNextPage ? "Loading…" : "Load more repositories"}
        </Button>
      )}
      {repositories.error && <LoadError subject="repositories" error={repositories.error} retry={() => void (repositories.isFetchNextPageError ? repositories.fetchNextPage() : repositories.refetch())} />}
      {tags.error && <LoadError subject="tags" error={tags.error} retry={() => void tags.refetch()} />}
    </fieldset>
  )
}
