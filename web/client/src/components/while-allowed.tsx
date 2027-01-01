import type { ReactNode } from "react"
import type { UseQueryResult } from "@tanstack/react-query"
import { Alert, AlertDescription } from "@/components/ui/alert"
import { Button } from "@/components/ui/button"
import { refused } from "@/lib/api"
import { DialogGate, useCloudRight, useUIMenu } from "@/lib/hooks"

// Around dialogs that change something. The button that opens one goes away with the right; a dialog that is open then
// stays, with what was typed in it, and its controls are off until `answer` says again that the person may.
// done: the dialog shows its result and sends nothing more.
export function WhileAllowed({ answer, may = true, done = false, children }: {
  answer: Pick<UseQueryResult, "isSuccess" | "isError" | "isFetching" | "error" | "refetch">
  may?: boolean
  done?: boolean
  children: ReactNode
}) {
  const shut = !done && !(answer.isSuccess && may)
  const unknown = answer.isError && !refused(answer.error)
  const why = shut && (answer.isSuccess || answer.isError) && (
    <Alert>
      <AlertDescription>
        <p>{unknown ? "Your access could not be checked, so nothing can be sent now." : "Your access here does not include this."}</p>
        {unknown && (
          <Button type="button" size="sm" variant="outline" disabled={answer.isFetching} onClick={() => void answer.refetch()}>Check again</Button>
        )}
      </AlertDescription>
    </Alert>
  )
  return <DialogGate.Provider value={{ shut, why }}>{children}</DialogGate.Provider>
}

export function WhileMayManage({ pid, done, children }: { pid: string; done?: boolean; children: ReactNode }) {
  return <WhileAllowed answer={useUIMenu(pid)} may={useCloudRight(pid, "manage")} done={done}>{children}</WhileAllowed>
}
