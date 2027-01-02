import { TriangleAlert } from "lucide-react"

import { Alert, AlertDescription } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"

// Stands where a list would be when its read failed: an empty list would say that there is nothing.
export function LoadError({ subject, error, retry }: { subject: string; error: Error; retry: () => unknown }) {
  return (
    <Alert variant="destructive">
      <TriangleAlert aria-hidden="true" />
      <AlertDescription>
        <p>Could not load {subject}: {error.message}</p>
        <Button type="button" size="sm" variant="outline" onClick={() => void retry()}>Retry {subject}</Button>
      </AlertDescription>
    </Alert>
  )
}
