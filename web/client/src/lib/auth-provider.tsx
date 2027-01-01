// The components around the sign-in: the provider of its state, the question about another
// account, and the bridge that hands its token to the API client.
// The user manager and the hooks are in lib/auth.tsx.
import { useEffect, useRef, useState } from "react"
import { AuthProvider } from "react-oidc-context"
import { ErrorResponse, type User } from "oidc-client-ts"
import { cookiePlaces, lastAccount, markSigninTried, rememberAccount, setReturnPath } from "./signin"
import { apiFetchEnvelope, setSsoRefusalHandler, setTokenProvider } from "./api"
import { config } from "./config"
import { Button } from "@/components/ui/button"
import { MOCK_ENABLED } from "@/mocks/enabled"
import { userManager, useAuth } from "./auth"

// strip ?code&state from the URL after the redirect completes; the page that asked for the sign-in is restored by
// the router (App.tsx), and only as a path of this console (lib/signin.ts).
const onSigninCallback = (user: User | undefined) => {
  // An invitation link signs in without the attempt; the admin console has none, so its callback marks nothing.
  markSigninTried()
  setReturnPath(user?.state)
  window.history.replaceState({}, document.title, window.location.pathname)
}

function InsecureContextScreen() {
  return (
    <main className="flex min-h-screen items-center justify-center bg-background p-6 text-foreground">
      <div className="flex max-w-md flex-col items-center gap-4 text-center" role="alert">
        <h1 className="font-display text-2xl font-medium">This console must be served over HTTPS</h1>
        <p className="text-muted-foreground">
          Signing in needs a secure connection, and this page was opened over plain HTTP. Open the console at its
          https:// address.
        </p>
        <p className="text-sm text-muted-foreground">
          For administrators: an installation that is meant to run on plain HTTP sets{" "}
          <span className="font-mono text-xs">PROXCLOUD_ALLOW_INSECURE_AUTH=true</span> on the console container.
        </p>
      </div>
    </main>
  )
}

export function ProxCloudAuthProvider({ children }: { children: React.ReactNode }) {
  if (MOCK_ENABLED) return <>{children}</>
  if (!userManager) return <InsecureContextScreen />
  return (
    <AuthProvider userManager={userManager} onSigninCallback={onSigninCallback}>
      {children}
    </AuthProvider>
  )
}

// The automatic renewal (shortly before the access token expires) was refused by the identity
// provider: the session is over there, so it ends here too and the login page shows. A network
// error is not a refusal; the next API call settles that one (a 401, see lib/api.ts).
function useEndSessionOnRefusedRenewal() {
  useEffect(() => {
    if (!userManager) return
    return userManager.events.addSilentRenewError((error) => {
      if (error instanceof ErrorResponse) void userManager?.removeUser()
    })
  }, [])
}

// The account is not the one that signed in last in this browser: ask before anything of the console runs. On the first
// sign-in in a browser there is no last time, and nothing is asked.
export function AccountCheck({ children }: { children: React.ReactNode }) {
  const auth = useAuth()
  const [last, setLast] = useState(lastAccount)
  const profile = auth.isAuthenticated ? auth.user?.profile : undefined
  const sub = profile?.sub
  const name = profile?.email ?? profile?.preferred_username ?? sub ?? ""
  const changed = !!sub && !!last && last.sub !== sub

  useEffect(() => {
    if (sub && !changed) rememberAccount({ sub, name })
  }, [sub, name, changed])

  if (!changed) return <>{children}</>
  return (
    <main className="flex min-h-screen items-center justify-center bg-background p-6 text-foreground">
      <div className="flex max-w-md min-w-0 flex-col items-center gap-5 text-center" role="alert">
        <h1 className="max-w-full font-display text-2xl font-medium wrap-anywhere">You are now signed in as {name}</h1>
        <p className="max-w-full text-muted-foreground wrap-anywhere">
          Last time it was {last.name === name ? "another account with this name" : last.name}. If this is not your account, sign out
          and delete the cookies of {cookiePlaces(config.authIssuer)} in this browser.
        </p>
        <div className="flex flex-wrap justify-center gap-3">
          <Button onClick={() => setLast({ sub, name })}>Continue</Button>
          <Button variant="outline" onClick={() => void auth.signoutRedirect()}>Sign out</Button>
        </div>
      </div>
    </main>
  )
}

const SSO_REFUSALS: Record<string, string> = {
  sso_required: "Your organization asks you to sign in with its own provider. Sign out, then enter your work email.",
  sso_domain_not_allowed: "Your identity provider cannot sign in this email address. Ask your administrator to verify the domain.",
  sso_idp_mismatch: "This account belongs to a different identity provider. Sign in through your organization's provider.",
  sso_idp_disabled: "The identity provider you signed in with is turned off. Contact your administrator.",
  sso_guest_not_proven: "Your organization's Microsoft sign-in did not say who you are well enough to let you in as a guest. Ask the organization that invited you to check its guest settings.",
  sso_guest_not_invited: "There is no open invitation for this address. Ask the organization for a new one.",
  sso_guest_has_account: "This address already has an account here. Sign out and sign in the way you did before.",
  sso_unavailable: "The sign-in rules could not be checked just now. Try again in a minute.",
  sso_operator_refused: "Single sign-on accounts cannot use this console.",
}

// The user init runs once per sign-in: the key holds the Keycloak session (sid, else auth_time), so a
// new sign-in in the same tab posts /user again, while a reload or a token renewal does not. An address confirmed
// within the session posts it again too: /user is where the API learns that the address is proven.
function userInitKey(profile?: { sub?: string; sid?: string; auth_time?: number; email_verified?: boolean }) {
  if (!profile?.sub) return undefined
  return `${profile.sub}:${profile.sid ?? profile.auth_time ?? ""}${profile.email_verified ? ":proven" : ""}`
}

// Wires the bearer token into the API client + runs the user init of each sign-in. The first render waits
// for the init: on a first SSO sign-in it is what adds the person to their organization.
export function AuthBridge({ children }: { children: React.ReactNode }) {
  const auth = useAuth()
  const started = useRef("")
  const [attempt, setAttempt] = useState(0)
  const initKey = userInitKey(auth.user?.profile)
  const [initDone, setInitDone] = useState(() => MOCK_ENABLED || sessionStorage.getItem("proxcloud.userInit") === initKey)
  const [refusal, setRefusal] = useState("")

  // Nothing to wait for: this sign-in was initialized before, or it has nothing to initialize.
  if (auth.isAuthenticated && !initDone && (!auth.user?.id_token || sessionStorage.getItem("proxcloud.userInit") === initKey)) {
    setInitDone(true)
  }

  setTokenProvider(() => auth.user?.access_token)
  setSsoRefusalHandler(setRefusal)
  useEndSessionOnRefusedRenewal()

  useEffect(() => {
    if (!auth.isAuthenticated) return
    if (!auth.user?.id_token || sessionStorage.getItem("proxcloud.userInit") === initKey) return
    const run = `${initKey ?? ""}#${attempt}`
    if (started.current === run) return
    started.current = run
    // A marker only: the API takes everything from the access token it already checked.
    apiFetchEnvelope("/user", { method: "POST", form: { init: "1" } })
      .then(() => sessionStorage.setItem("proxcloud.userInit", initKey ?? ""))
      .catch((e) => console.warn("user init failed", e))
      .finally(() => setInitDone(true))
  }, [auth.isAuthenticated, auth.user, initKey, attempt])

  const retry = () => {
    setRefusal("")
    // The refusal may have been the user init itself: let the effect run it again without reloading the page.
    if (auth.isAuthenticated && auth.user?.id_token && sessionStorage.getItem("proxcloud.userInit") !== initKey) {
      setInitDone(false)
      setAttempt((n) => n + 1)
    }
  }

  if (refusal) {
    return (
      <main className="flex min-h-screen items-center justify-center bg-background p-6 text-foreground">
        <div className="flex max-w-md flex-col items-center gap-5 text-center" role="alert">
          <h1 className="font-display text-2xl font-medium">{refusal === "sso_unavailable" ? "Sign-in rules not available" : "Single sign-on required"}</h1>
          <p className="text-muted-foreground">{SSO_REFUSALS[refusal] ?? "Your session is not allowed by your organization's sign-in rules."}</p>
          {refusal === "sso_unavailable" ? <Button onClick={retry}>Try again</Button> : null}
          <Button
            variant={refusal === "sso_unavailable" ? "outline" : "default"}
            onClick={() => {
              sessionStorage.removeItem("proxcloud.userInit")
              void auth.signoutRedirect()
            }}
          >
            Sign out
          </Button>
        </div>
      </main>
    )
  }
  if (auth.isAuthenticated && !initDone) {
    return <div className="flex min-h-screen items-center justify-center text-muted-foreground">Signing in…</div>
  }
  return <>{children}</>
}
