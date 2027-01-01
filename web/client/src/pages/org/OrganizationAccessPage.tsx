import { useState } from "react"
import { Link, useParams } from "react-router-dom"
import { KeyRound } from "lucide-react"
import { EmptyState } from "@/components/empty-state"
import { Button } from "@/components/ui/button"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import type { Organization } from "@/lib/types"
import { AccessGrants } from "./AccessGrants"
import { Groups } from "./Groups"
import { useAccessLists } from "./useAccessLists"
import { useOrganizations } from "./useOrg"

function OrganizationAccess({ org }: { org?: Organization }) {
  const lists = useAccessLists("", org)
  const [tab, setTab] = useState("access")
  const shown = [["access", "Access", lists.organization], ["groups", "Groups", lists.groups]] as const
  const tabs = shown.filter(([, , on]) => on)
  if (lists.loading) return <p role="status">Loading…</p>
  if (!org || !lists.managesOrg || !tabs.length) {
    return <EmptyState icon={KeyRound} title="Nothing to manage here"
      hint="Access and groups are shown to people who manage the members of the organization, once the operator has switched them on." />
  }
  return (
    <Tabs value={tabs.some(([value]) => value === tab) ? tab : tabs[0][0]} onValueChange={setTab} className="gap-4">
      <TabsList variant="line" aria-label="Organization access" className="max-w-full flex-wrap justify-start gap-y-3">
        {tabs.map(([value, label]) => <TabsTrigger key={value} value={value}>{label}</TabsTrigger>)}
      </TabsList>
      {lists.organization && <TabsContent value="access"><AccessGrants pid="" orgId={org.id} lists={lists} /></TabsContent>}
      {lists.groups && <TabsContent value="groups"><Groups pid="" org={org} lists={lists} groups={lists.groups} /></TabsContent>}
    </Tabs>
  )
}

// "/organizations/:orgId/access": the tabs Access and Groups of the Members page for an organization in which the person
// sees no project. What belongs to a project stays on that page.
export default function OrganizationAccessPage() {
  const { orgId = "" } = useParams()
  const orgs = useOrganizations()
  const org = orgs.data?.find((o) => o.id === orgId)
  return (
    <main className="min-h-screen bg-background px-4 py-6 text-foreground md:px-6">
      <div className="mx-auto w-full max-w-6xl">
        <div className="mb-6 flex flex-wrap items-center justify-between gap-3 text-sm">
          <span className="font-medium wrap-anywhere">{org?.name}</span>
          <Link to="/" className="underline underline-offset-4">Back to the start page</Link>
        </div>
        {orgs.isLoading ? <p role="status">Loading…</p> : orgs.error ? (
          <p role="alert" className="text-sm text-destructive-text wrap-anywhere">
            Could not load the organization: {orgs.error.message} <Button variant="outline" size="sm" onClick={() => void orgs.refetch()}>Retry</Button>
          </p>
        ) : <OrganizationAccess key={orgId} org={org} />}
      </div>
    </main>
  )
}
