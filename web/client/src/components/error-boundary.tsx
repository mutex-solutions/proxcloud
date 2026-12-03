import { Component, type ErrorInfo, type ReactNode } from "react"
import { Button } from "@/components/ui/button"

// After a deploy, a tab that still runs the previous index.html asks for chunks that no longer
// exist. Each browser words that failure differently; Vite adds its own for a preloaded stylesheet.
const CHUNK_ERROR =
  /Failed to fetch dynamically imported module|error loading dynamically imported module|Importing a module script failed|Unable to preload CSS|ChunkLoadError/i

const RELOAD_KEY = "proxcloud.chunkReload"
const RELOAD_WINDOW_MS = 60_000

function isChunkLoadError(error: unknown): boolean {
  return CHUNK_ERROR.test(error instanceof Error ? `${error.name}: ${error.message}` : String(error))
}

// Reloads to pick up the new build, at most once a minute per tab: a chunk that is really
// missing must end on the screen below, not in a reload loop.
function reloadOnce(): boolean {
  try {
    const last = Number(sessionStorage.getItem(RELOAD_KEY) ?? 0)
    if (Date.now() - last < RELOAD_WINDOW_MS) return false
    sessionStorage.setItem(RELOAD_KEY, String(Date.now()))
  } catch {
    return false // no sessionStorage: nothing can guard the loop
  }
  window.location.reload()
  return true
}

type State = { error: unknown; reloading: boolean }

// Last line of defense around the whole app: without it a render error leaves a white page.
export class ErrorBoundary extends Component<{ children: ReactNode }, State> {
  state: State = { error: undefined, reloading: false }

  static getDerivedStateFromError(error: unknown): Partial<State> {
    return { error }
  }

  componentDidCatch(error: unknown, info: ErrorInfo) {
    console.error("proxcloud: render error", error, info.componentStack)
    if (isChunkLoadError(error) && reloadOnce()) this.setState({ reloading: true })
  }

  render() {
    const { error, reloading } = this.state
    if (error === undefined) return this.props.children
    if (reloading) {
      return <div className="flex min-h-screen items-center justify-center text-muted-foreground">Updating…</div>
    }
    const stale = isChunkLoadError(error)
    return (
      <main className="flex min-h-screen items-center justify-center bg-background p-6 text-foreground">
        <div className="flex max-w-md flex-col items-center gap-5 text-center" role="alert">
          <h1 className="font-display text-2xl font-medium">Something went wrong</h1>
          <p className="text-muted-foreground">
            {stale
              ? "A new version of the console was deployed and this page could not load it. Reload to continue."
              : "The console hit an unexpected error. Reload the page to continue; if it keeps happening, contact your administrator."}
          </p>
          <Button onClick={() => window.location.reload()}>Reload</Button>
        </div>
      </main>
    )
  }
}
