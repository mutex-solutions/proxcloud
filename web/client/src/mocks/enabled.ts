// Mock-mode flag + the tiny bits that must be importable from production code
// paths (lib/auth). Everything heavy (fixtures, handlers) lives behind the
// dynamic import in main.tsx so real builds don't carry it.
// DEV too: a production build (vite build) never enables mocks, whatever VITE_MOCK was at build time.
export const MOCK_ENABLED = import.meta.env.DEV && import.meta.env.VITE_MOCK === "1"

export const mockProfile = {
  sub: "mock-user-0001",
  email: "dev@example.com",
  name: "Dev User",
  preferred_username: "dev",
  sid: "mock-session",
}

// `?logged-out` in the URL previews the unauthenticated experience (login
// page) while in mock mode.
const loggedOut =
  typeof window !== "undefined" && new URLSearchParams(window.location?.search).has("logged-out")

// Mimics the react-oidc-context state surface the app consumes
// (isLoading/isAuthenticated/user.profile/signin*/signout*).
export const mockAuthState = {
  isLoading: false,
  isAuthenticated: !loggedOut,
  activeNavigator: undefined,
  error: undefined,
  user: {
    access_token: "mock-access-token",
    id_token: "mock-id-token",
    token_type: "Bearer",
    profile: mockProfile,
    expired: false,
  },
  // The sign-in page's requests, for the specs (e2e/login.spec.ts): nothing leaves the page in mock mode.
  signinRedirect: async (args?: unknown) => {
    ;((globalThis as { __signinCalls?: unknown[] }).__signinCalls ??= []).push(args ?? {})
  },
  signinSilent: async () => null,
  signoutRedirect: async () => {
    window.location.href = "/"
  },
  removeUser: async () => {},
  clearStaleState: async () => {},
  startSilentRenew: () => {},
  stopSilentRenew: () => {},
  revokeTokens: async () => {},
}
