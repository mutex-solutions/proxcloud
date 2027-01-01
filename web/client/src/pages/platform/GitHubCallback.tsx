import { useEffect, useRef, useState } from "react"
import { Link } from "react-router-dom"
import { apiFetch } from "@/lib/api"
import { useAuth, userManager } from "@/lib/auth"
import { gitHubReturnStatus, takeGitHubReturn } from "@/lib/github-return"
import { Button } from "@/components/ui/button"
import type { Installation } from "./GitHubConnect"

type List = { projectId: string; installations?: Installation[] | null; purpose?: string; organization?: string }
const returnMessages = {
  approval: "Approval requested. Connect again after the GitHub owner approves.",
  missing: "No GitHub authorization to finish. Connect again.",
  ready: "Checking your GitHub authorization…",
}

export default function GitHubCallback() {
  const auth = useAuth()
  const started = useRef(false), renewed = useRef(false)
  const [initial] = useState(gitHubReturnStatus)
  const [renewalFailed, setRenewalFailed] = useState(false)
  const [message, setMessage] = useState<string>()
  const [list, setList] = useState<List>(), [state, setState] = useState("")
  const [ids, setIds] = useState<number[]>([]), [saving, setSaving] = useState(false)
  useEffect(() => {
    if (auth.isLoading || started.current) return
    if (!auth.isAuthenticated) {
      if (!renewed.current) {
        renewed.current = true
        void (async () => {
          if (userManager && (await userManager.getUser())?.refresh_token && await userManager.signinSilent()) return
          setRenewalFailed(true)
        })().catch(() => setRenewalFailed(true))
      }
      return
    }
    started.current = true
    const ret = takeGitHubReturn()
    if (!ret?.code || !ret.state || ret.denied) return
    void apiFetch<List>("/github/callback", { body: { code: ret.code, state: ret.state } })
      .then(result => {
        setList(result)
        if (result.purpose === "runners") { setMessage(`Verified administrator access and connected ${result.organization} for runners. No pool was started.`); return }
        setState(ret.state); setMessage("")
      })
      .catch(() => setMessage("Could not confirm the GitHub connection. Check the project's connection before trying again."))
  }, [auth.isAuthenticated, auth.isLoading])
  const agents = list?.purpose === "agents"
  async function save() {
    setSaving(true)
    try {
      await apiFetch("/github/callback", { body: { state, repositoryIds: ids } })
      setState(""); setMessage(agents ? "Saved the repositories for coding tasks of this project."
        : "Saved the project’s repository selection. Check the Builds tab on functions using these repositories for their current status.")
    } catch { setState(""); setMessage("Could not confirm the save. Check the project's repository list before connecting again.") }
  }
  const signedIn = !auth.isLoading && auth.isAuthenticated
  const status = signedIn ? (message ?? returnMessages[initial])
    : renewalFailed && !auth.isLoading ? "Your session ended. Sign in and connect again." : "Checking your session…"
  return <main className="mx-auto max-w-xl space-y-4 p-6">
    <h1 className="text-xl font-semibold">Connect GitHub</h1>
    {status && <p role="status">{status}</p>}
    {signedIn && state && list && <>
      <p>{agents ? <>Choose the repositories that coding tasks of project <strong>{list.projectId}</strong> may read, and in which the portal may open draft pull requests after you approved a change.</>
        : <>Choose the repositories project <strong>{list.projectId}</strong> may read.</>} This replaces its previous selection, including repositories from other installations. Saving none removes them all.</p>
      <p>{agents ? "Draft pull requests work only while your GitHub account may push to the repository."
        : "This project grant does not track later changes to your personal GitHub permissions."}</p>
      {(list.installations ?? []).map(i => <fieldset key={i.id}><legend>{i.account}</legend>{(i.repositories ?? []).map(r =>
        <label key={r.id} className="block"><input type="checkbox" checked={ids.includes(r.id)} disabled={saving}
          onChange={e => setIds(e.target.checked ? [...ids, r.id] : ids.filter(id => id !== r.id))} /> {r.full_name}</label>)}</fieldset>)}
      <Button disabled={saving} onClick={() => void save()}>{ids.length ? `Save ${ids.length} selected` : "Remove all repository grants"}</Button>
    </>}
    <Link className="block underline" to={signedIn && list ? `/p/${encodeURIComponent(list.projectId)}/${agents ? "coding" : list.purpose === "runners" ? "runners" : "functions"}` : "/"}>Return to console</Link>
  </main>
}
