import { Suspense, lazy, useEffect } from "react"
import { createBrowserRouter, createRoutesFromElements, Navigate, Outlet, Route, RouterProvider, useNavigate } from "react-router-dom"
import { ErrorBoundary } from "@/components/error-boundary"
import { ErrorResponse } from "oidc-client-ts"
import { useAuth, useSigninWithoutInteraction } from "@/lib/auth"
import { pendingReturnPath, setReturnPath, takeReturnPath } from "@/lib/signin"
import { AdminShell } from "@/components/layout/AdminShell"
import { LoginPage } from "@/pages/Login"
import { DashboardPage } from "@/pages/Dashboard"

const lazyPage = (loader: () => Promise<{ default: React.ComponentType }>) => {
  const C = lazy(loader)
  return (
    <Suspense fallback={<div className="py-20 text-center text-muted-foreground">Loading…</div>}>
      <C />
    </Suspense>
  )
}

function Protected({ children }: { children: React.ReactNode }) {
  const auth = useAuth()
  const signingIn = useSigninWithoutInteraction()
  if (auth.isLoading || signingIn) {
    return <div className="flex min-h-screen items-center justify-center text-muted-foreground">Checking session…</div>
  }
  if (!auth.isAuthenticated) return <LoginPage />
  return <>{children}</>
}

// After a sign-in, back to the page that asked for it. The sign-in callback keeps it only when it is a path of this
// console (lib/signin.ts). A callback that failed (login_required after a sign-in without interaction, or an error)
// goes back there too, which also takes its parameters out of the address bar: the login page shows on that page.
function ReturnAfterSignIn() {
  const auth = useAuth()
  const navigate = useNavigate()
  useEffect(() => {
    if (!auth.isAuthenticated) return
    const to = takeReturnPath()
    if (to && to !== "/") navigate(to, { replace: true })
  }, [auth.isAuthenticated, navigate])
  useEffect(() => {
    if (auth.error?.source !== "signinCallback") return
    const failed = auth.error.innerError
    setReturnPath(failed instanceof ErrorResponse ? failed.state : undefined)
    navigate(takeReturnPath(), { replace: true })
  }, [auth.error, navigate])
  return null
}

// "/" is where a sign-in comes back to: the page that asked for it, else the dashboard.
function Index() {
  const to = pendingReturnPath()
  return <Navigate to={to && to !== "/" ? to : "dashboard"} replace />
}

// A data router can block Back and Forward before they unmount a changed form.
const router = createBrowserRouter([
  {
    id: "root",
    element: <ErrorBoundary><Outlet /><ReturnAfterSignIn /></ErrorBoundary>,
    children: createRoutesFromElements(
      <>
        <Route
          path="/"
          element={
            <Protected>
              <AdminShell />
            </Protected>
          }
        >
          <Route index element={<Index />} />
          <Route path="dashboard" element={<DashboardPage />} />

          {/* Client area */}
          <Route path="clients/users" element={lazyPage(() => import("@/pages/clients/UsersPage"))} />
          <Route path="clients/users/:id" element={lazyPage(() => import("@/pages/clients/UserDetailPage"))} />
          <Route path="clients/organizations" element={lazyPage(() => import("@/pages/clients/OrganizationsPage"))} />
          <Route path="clients/organizations/:id" element={lazyPage(() => import("@/pages/clients/OrganizationDetailPage"))} />
          <Route path="clients/billing-profiles" element={lazyPage(() => import("@/pages/clients/BillingProfilesPage"))} />
          <Route path="clients/billing-profiles/:id" element={lazyPage(() => import("@/pages/clients/BillingProfileDetailPage"))} />
          <Route path="clients/projects" element={lazyPage(() => import("@/pages/clients/ProjectsPage"))} />
          <Route path="clients/projects/:id" element={lazyPage(() => import("@/pages/clients/ProjectDetailPage"))} />
          <Route path="clients/bills" element={lazyPage(() => import("@/pages/clients/BillsPage"))} />
          <Route path="clients/transactions" element={lazyPage(() => import("@/pages/clients/TransactionsPage"))} />
          <Route path="clients/account-credits" element={lazyPage(() => import("@/pages/clients/AccountCreditsPage"))} />
          <Route path="clients/bank-transfers" element={lazyPage(() => import("@/pages/clients/BankTransfersPage"))} />
          <Route path="clients/validations" element={lazyPage(() => import("@/pages/clients/ValidationsPage"))} />
          <Route path="clients/cloud-resources" element={lazyPage(() => import("@/pages/clients/CloudResourcesPage"))} />
          <Route path="clients/cloud-resources/:id" element={lazyPage(() => import("@/pages/clients/CloudResourceDetailPage"))} />

          {/* Billing setup */}
          <Route path="system/price-plans" element={lazyPage(() => import("@/pages/system/PricePlansPage"))} />
          <Route path="system/price-plans/:id" element={lazyPage(() => import("@/pages/system/PricePlanDetailPage"))} />
          <Route path="system/taxes" element={lazyPage(() => import("@/pages/system/TaxesPage"))} />
          <Route path="system/savings-plans" element={lazyPage(() => import("@/pages/system/SavingsPlansPage"))} />
          <Route path="system/promotions" element={lazyPage(() => import("@/pages/system/PromotionsPage"))} />

          {/* Platform */}
          <Route path="setup" element={lazyPage(() => import("@/pages/setup/SetupPage"))} />
          {/* The API redirects an install without a platform configuration here. */}
          <Route path="onboarding" element={<Navigate to="/setup" replace />} />
          <Route path="system/cloud-providers" element={lazyPage(() => import("@/pages/system/CloudProvidersPage"))} />
          <Route path="system/cloud-providers/:id" element={lazyPage(() => import("@/pages/system/CloudProviderDetailPage"))} />
          <Route path="system/physical-servers" element={lazyPage(() => import("@/pages/system/MetalPage"))} />
          <Route path="system/migration" element={lazyPage(() => import("@/pages/system/MigrationPage"))} />
          <Route path="system/template-updates" element={lazyPage(() => import("@/pages/system/TemplateUpdatesPage"))} />
          <Route path="system/reverse-dns" element={lazyPage(() => import("@/pages/system/ReverseDnsPage"))} />
          <Route path="platform" element={lazyPage(() => import("@/pages/platform/PlatformPage"))} />
          <Route path="system/runners" element={lazyPage(() => import("@/pages/system/RunnersPage"))} />
          <Route path="system/catalog" element={lazyPage(() => import("@/pages/system/CatalogPage"))} />
          <Route path="system/pve-flavors" element={lazyPage(() => import("@/pages/system/PVEFlavorsPage"))} />
          <Route path="system/apps" element={lazyPage(() => import("@/pages/system/AppsPage"))} />
          <Route path="system/templates" element={lazyPage(() => import("@/pages/system/TemplatesPage"))} />
          <Route path="system/integrations" element={lazyPage(() => import("@/pages/system/IntegrationsPage"))} />
          <Route path="system/configuration" element={lazyPage(() => import("@/pages/system/ConfigurationPage"))} />
          <Route path="system/billing-configuration" element={lazyPage(() => import("@/pages/system/BillingConfigurationPage"))} />
          <Route path="system/menu" element={lazyPage(() => import("@/pages/system/MenuPage"))} />
          <Route path="system/roles" element={lazyPage(() => import("@/pages/system/RolesPage"))} />
          <Route path="system/hmac-keys" element={lazyPage(() => import("@/pages/system/HmacKeysPage"))} />
          <Route path="system/sso" element={lazyPage(() => import("@/pages/system/SsoPage"))} />
          <Route path="system/sign-in-providers" element={lazyPage(() => import("@/pages/system/SignInProvidersPage"))} />
          <Route path="audit" element={lazyPage(() => import("@/pages/AuditPage"))} />
        </Route>
        {/* Public documentation (no auth) — markdown-driven, see src/docs/. */}
        <Route path="/docs" element={lazyPage(() => import("@/pages/docs/DocsPage"))} />
        <Route path="/docs/*" element={lazyPage(() => import("@/pages/docs/DocsPage"))} />
        <Route path="*" element={<Navigate to="/" replace />} />
      </>,
    ),
  },
])

export default function App() {
  return <RouterProvider router={router} />
}
