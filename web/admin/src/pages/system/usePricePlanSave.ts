import { useIsMutating, useMutation, useQueryClient } from "@tanstack/react-query"
import { toast } from "sonner"
import { ApiError } from "@/lib/api"

// The API assigns a fresh ID on every create. A lost reply is not a refusal:
// show the list again rather than offering to submit the same price twice.
export function usePricePlanSave<T, V = void>({ listPath, close, mutationFn, onSuccess }: {
  listPath: string
  close: () => void
  mutationFn: (value: V) => Promise<T>
  onSuccess: (result: T) => void
}) {
  const qc = useQueryClient()
  const mutationKey = ["price-plan-save", listPath]
  const isPending = useIsMutating({ mutationKey }) > 0
  const refresh = () => qc.invalidateQueries({ queryKey: ["admin-list", listPath] })
  const { mutate } = useMutation({
    mutationKey,
    mutationFn,
    onSuccess: (result) => {
      close()
      onSuccess(result)
      return refresh()
    },
    onError: (error) => {
      // 502 and 504 are a proxy's words for an API whose reply it never got.
      if (error instanceof ApiError && error.status !== 502 && error.status !== 504) {
        toast.error(error.message)
        return
      }
      close()
      toast.warning("Result unknown. Check the list before trying again.", { duration: 10000 })
      return refresh()
    },
  })
  // The cache marks a mutation pending synchronously, before the button re-renders.
  return {
    isPending,
    mutate(value: V) {
      if (!qc.isMutating({ mutationKey })) mutate(value)
    },
  }
}
