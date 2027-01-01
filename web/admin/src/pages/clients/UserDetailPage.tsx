import { useState } from "react"
import { Link, useNavigate, useParams } from "react-router-dom"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { Building2, FolderKanban, KeyRound, Server, Trash2 } from "lucide-react"
import { toast } from "sonner"
import { PageHeader } from "@/components/layout/PageHeader"
import { EmptyState } from "@/components/empty-state"
import { StatusBadge } from "@/components/status-badge"
import { Badge } from "@/components/ui/badge"
import {
  Breadcrumb,
  BreadcrumbItem,
  BreadcrumbLink,
  BreadcrumbList,
  BreadcrumbPage,
  BreadcrumbSeparator,
} from "@/components/ui/breadcrumb"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog"
import { Skeleton } from "@/components/ui/skeleton"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { apiFetch } from "@/lib/api"
import { fmtDate, fmtDateTime } from "@/lib/format"
import { useAdminGet, useAdminList } from "@/lib/hooks"

// GET /admin/user/{id} (user.go userGet) → the user.User domain JSON.
type UserDetail = {
  id?: string
  sub?: string
  email?: string
  emailConfirmedAt?: string
  firstName?: string
  lastName?: string
  identities?: Array<{ sub?: string; issuer?: string }>
  createdAt?: string
  deletingAt?: string // a delete began and has not finished
}

// GET /admin/cloud-resource/user/{userId} → cloud.CloudResource: name/status live under
// data.<typeKey> (data.server.name, data.network.name, …).
type CloudResource = {
  id?: string
  type?: string
  externalId?: string
  region?: string
  data?: Record<string, unknown>
  createdAt?: string
}

// GET /admin/user-management/credentials?sub= (usermanagement.go userCredentialAdminDto).
type Credential = {
  id?: string
  sub?: string
  type?: string
  password?: { configured: boolean }
  totp?: { verified: boolean; deviceName?: string }
  createdAt?: string
}

// GET /admin/organizations/by-member/{sub} — RAW org docs (handler.go orgsByMember: no shaping,
// `_id` marshals as the hex string).
type RawOrg = {
  _id?: string
  id?: string
  name?: string
  billingProfileId?: string
  createdAt?: string
}

// GET /admin/project/by-user?sub= — RAW project docs (handler.go projectsByUser).
type RawProject = {
  _id?: string
  id?: string
  name?: string
  status?: string
  organizationId?: string
  createdAt?: string
}

const docId = (d: { _id?: string; id?: string }) => d.id ?? d._id

function dataField(cr: CloudResource, key: "name" | "status"): string | undefined {
  for (const v of Object.values(cr.data ?? {})) {
    if (v && typeof v === "object") {
      const s = (v as Record<string, unknown>)[key]
      if (typeof s === "string" && s) return s
    }
  }
  return undefined
}

function Field({ label, value, mono }: { label: string; value?: React.ReactNode; mono?: boolean }) {
  return (
    <div>
      <p className="text-eyebrow mb-1">{label}</p>
      <p className={mono ? "font-mono text-xs" : "text-sm"}>{value || "—"}</p>
    </div>
  )
}

function ErrorPanel({ error }: { error: unknown }) {
  return (
    <div className="border bg-muted/40 p-6 text-sm text-muted-foreground">
      {error instanceof Error ? error.message : "Something went wrong"}
    </div>
  )
}

export default function UserDetailPage() {
  const { id = "" } = useParams()
  const navigate = useNavigate()
  const qc = useQueryClient()

  const { data: user, isLoading, error } = useAdminGet<UserDetail>(`/admin/user/${id}`, !!id)
  const sub = user?.sub ?? ""
  const resources = useAdminList<CloudResource>(`/admin/cloud-resource/user/${id}`, !!id)
  const orgs = useAdminList<RawOrg>(`/admin/organizations/by-member/${encodeURIComponent(sub)}`, !!sub)
  const projects = useAdminList<RawProject>(`/admin/project/by-user?sub=${encodeURIComponent(sub)}`, !!sub)
  const credsPath = `/admin/user-management/credentials?sub=${encodeURIComponent(sub)}`
  const creds = useAdminList<Credential>(credsPath, !!sub)

  const [deleteOpen, setDeleteOpen] = useState(false)
  const [endKeysOpen, setEndKeysOpen] = useState(false)
  const [credToDelete, setCredToDelete] = useState<Credential | null>(null)


  // DELETE /admin/user-management/credentials/{credentialId}?sub= (usermanagement.go).
  const deleteCredential = useMutation({
    mutationFn: (credentialId: string) =>
      apiFetch(`/admin/user-management/credentials/${credentialId}?sub=${encodeURIComponent(sub)}`, {
        method: "DELETE",
      }),
    onSuccess: () => {
      toast.success("Credential deleted")
      setCredToDelete(null)
      qc.invalidateQueries({ queryKey: ["admin-list", credsPath] })
    },
    onError: (e: Error) => toast.error(e.message),
  })


  // DELETE /admin/user/{id}/credentials (user.go userEndCredentials).
  const endKeys = useMutation({
    mutationFn: () => apiFetch<{ ended: number }>(`/admin/user/${id}/credentials`, { method: "DELETE" }),
    onSuccess: (r) => {
      toast.success(`Keys and tokens ended: ${r.ended}`)
      setEndKeysOpen(false)
    },
    onError: (e: Error) => toast.error(e.message),
  })

  // DELETE /admin/user/{id} (user.go userDelete).
  const deleteUser = useMutation({
    mutationFn: () => apiFetch(`/admin/user/${id}`, { method: "DELETE" }),
    onSuccess: () => {
      toast.success("User deleted")
      navigate("/clients/users")
    },
    onError: (e: Error) => toast.error(e.message),
  })

  return (
    <>
      <PageHeader
        title={user?.email ?? (isLoading ? "Loading…" : "User")}
        eyebrow="Clients"
        description="Client account detail."
        breadcrumb={
          <Breadcrumb>
            <BreadcrumbList>
              <BreadcrumbItem>
                <BreadcrumbLink asChild>
                  <Link to="/clients/users">Users</Link>
                </BreadcrumbLink>
              </BreadcrumbItem>
              <BreadcrumbSeparator />
              <BreadcrumbItem>
                <BreadcrumbPage>{user?.email ?? id}</BreadcrumbPage>
              </BreadcrumbItem>
            </BreadcrumbList>
          </Breadcrumb>
        }
        actions={
          <>
            <Button variant="outline" size="sm" onClick={() => setEndKeysOpen(true)} disabled={!user}>
              <KeyRound className="size-4" /> End all keys
            </Button>
            <Button variant="destructive" size="sm" onClick={() => setDeleteOpen(true)} disabled={!user}>
              <Trash2 className="size-4" /> Delete user
            </Button>
          </>
        }
      />

      {isLoading ? (
        <Skeleton className="h-40" />
      ) : error ? (
        <ErrorPanel error={error} />
      ) : (
        <div className="space-y-6">
          {user?.deletingAt && (
            <div role="alert" className="border bg-muted/40 p-4 text-sm">
              The delete of this user began on {fmtDateTime(user.deletingAt)} and did not finish. Nothing they hold
              works any more. Delete the user again to finish it.
            </div>
          )}
          <Card>
            <CardHeader>
              <CardTitle className="text-base">Profile</CardTitle>
            </CardHeader>
            <CardContent className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
              <Field label="Email" value={user?.email} />
              <Field
                label="Email confirmed"
                value={user?.emailConfirmedAt ? fmtDateTime(user.emailConfirmedAt) : "Not yet confirmed here. Verification is checked at the next sign-in. A verified address is required to accept invitations."}
              />
              <Field label="First name" value={user?.firstName} />
              <Field label="Last name" value={user?.lastName} />
              <Field label="Sub" value={user?.sub} mono />
              <Field label="Created" value={fmtDateTime(user?.createdAt)} />
              <div>
                <p className="text-eyebrow mb-1">Identity issuers</p>
                <div className="flex flex-wrap gap-1.5">
                  {(user?.identities ?? []).length === 0 ? (
                    <span className="text-sm">—</span>
                  ) : (
                    (user?.identities ?? []).map((idn, i) => (
                      <Badge
                        key={i}
                        variant="secondary"
                        className="max-w-full whitespace-normal break-all font-mono text-xs"
                      >
                        {idn.issuer || "unknown"}
                      </Badge>
                    ))
                  )}
                </div>
              </div>
            </CardContent>
          </Card>

          <div>
            <h2 className="text-eyebrow mb-3">Organizations</h2>
            {orgs.isLoading && sub ? (
              <Skeleton className="h-24" />
            ) : orgs.error ? (
              <ErrorPanel error={orgs.error} />
            ) : (orgs.data?.data ?? []).length === 0 ? (
              <EmptyState icon={Building2} title="No organizations" hint="This user belongs to no organization." />
            ) : (
              <Card className="overflow-hidden py-0">
                <Table>
                  <TableHeader>
                    <TableRow>
                      <TableHead>Name</TableHead>
                      <TableHead>ID</TableHead>
                      <TableHead>Billing profile</TableHead>
                      <TableHead>Created</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {(orgs.data?.data ?? []).map((o) => (
                      <TableRow
                        key={docId(o)}
                        className="cursor-pointer"
                        onClick={() => docId(o) && navigate(`/clients/organizations/${docId(o)}`)}
                      >
                        <TableCell>
                          {docId(o) ? (
                            <Link
                              to={`/clients/organizations/${docId(o)}`}
                              className="inline-block py-1 font-medium hover:underline"
                              onClick={(e) => e.stopPropagation()}
                            >
                              {o.name ?? "—"}
                            </Link>
                          ) : (
                            <span className="font-medium">{o.name ?? "—"}</span>
                          )}
                        </TableCell>
                        <TableCell className="font-mono text-xs text-muted-foreground">{docId(o) ?? "—"}</TableCell>
                        <TableCell className="font-mono text-xs text-muted-foreground">
                          {o.billingProfileId ?? "—"}
                        </TableCell>
                        <TableCell className="text-muted-foreground">{fmtDate(o.createdAt)}</TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              </Card>
            )}
          </div>

          <div>
            <h2 className="text-eyebrow mb-3">Projects</h2>
            {projects.isLoading && sub ? (
              <Skeleton className="h-24" />
            ) : projects.error ? (
              <ErrorPanel error={projects.error} />
            ) : (projects.data?.data ?? []).length === 0 ? (
              <EmptyState icon={FolderKanban} title="No projects" hint="This user is a member of no project." />
            ) : (
              <Card className="overflow-hidden py-0">
                <Table>
                  <TableHeader>
                    <TableRow>
                      <TableHead>Name</TableHead>
                      <TableHead>Status</TableHead>
                      <TableHead>ID</TableHead>
                      <TableHead>Created</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {(projects.data?.data ?? []).map((p) => (
                      <TableRow
                        key={docId(p)}
                        className="cursor-pointer"
                        onClick={() => docId(p) && navigate(`/clients/projects/${docId(p)}`)}
                      >
                        <TableCell>
                          {docId(p) ? (
                            <Link
                              to={`/clients/projects/${docId(p)}`}
                              className="inline-block py-1 font-medium hover:underline"
                              onClick={(e) => e.stopPropagation()}
                            >
                              {p.name ?? "—"}
                            </Link>
                          ) : (
                            <span className="font-medium">{p.name ?? "—"}</span>
                          )}
                        </TableCell>
                        <TableCell>
                          <StatusBadge status={p.status} />
                        </TableCell>
                        <TableCell className="font-mono text-xs text-muted-foreground">{docId(p) ?? "—"}</TableCell>
                        <TableCell className="text-muted-foreground">{fmtDate(p.createdAt)}</TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              </Card>
            )}
          </div>

          <div>
            <h2 className="text-eyebrow mb-3">Cloud resources</h2>
            {resources.isLoading ? (
              <Skeleton className="h-32" />
            ) : resources.error ? (
              <ErrorPanel error={resources.error} />
            ) : (resources.data?.data ?? []).length === 0 ? (
              <EmptyState icon={Server} title="No cloud resources" hint="This user owns no cached cloud resources." />
            ) : (
              <Card className="overflow-hidden py-0">
                <Table>
                  <TableHeader>
                    <TableRow>
                      <TableHead>Type</TableHead>
                      <TableHead>Name</TableHead>
                      <TableHead>Region</TableHead>
                      <TableHead>Status</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {(resources.data?.data ?? []).map((cr) => (
                      <TableRow
                        key={cr.id ?? cr.externalId}
                        className={cr.id ? "cursor-pointer" : undefined}
                        onClick={() => cr.id && navigate(`/clients/cloud-resources/${cr.id}`)}
                      >
                        <TableCell className="font-mono text-xs">{cr.type ?? "—"}</TableCell>
                        <TableCell>
                          {cr.id ? (
                            <Link
                              to={`/clients/cloud-resources/${cr.id}`}
                              className="inline-block py-1 font-medium hover:underline"
                              onClick={(e) => e.stopPropagation()}
                            >
                              {dataField(cr, "name") ?? cr.externalId ?? "—"}
                            </Link>
                          ) : (
                            <span className="font-medium">{dataField(cr, "name") ?? cr.externalId ?? "—"}</span>
                          )}
                        </TableCell>
                        <TableCell className="font-mono text-xs text-muted-foreground">{cr.region ?? "—"}</TableCell>
                        <TableCell>
                          <StatusBadge status={dataField(cr, "status")} />
                        </TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              </Card>
            )}
          </div>

          <div>
            <h2 className="text-eyebrow mb-3">Credentials</h2>
            {creds.isLoading && sub ? (
              <Skeleton className="h-24" />
            ) : creds.error ? (
              <ErrorPanel error={creds.error} />
            ) : (creds.data?.data ?? []).length === 0 ? (
              <EmptyState
                icon={KeyRound}
                title="No credentials"
                hint="No credentials stored here. Passwords are held by the identity provider."
              />
            ) : (
              <Card className="overflow-hidden py-0">
                <Table>
                  <TableHeader>
                    <TableRow>
                      <TableHead>Type</TableHead>
                      <TableHead>State</TableHead>
                      <TableHead>Created</TableHead>
                      <TableHead className="w-10" />
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {(creds.data?.data ?? []).map((c, i) => (
                      <TableRow key={c.id ?? i}>
                        <TableCell className="font-mono text-xs">{c.type ?? "—"}</TableCell>
                        <TableCell>
                          {c.password ? (
                            <Badge variant={c.password.configured ? "secondary" : "outline"}>
                              {c.password.configured ? "configured" : "not configured"}
                            </Badge>
                          ) : c.totp ? (
                            <Badge variant={c.totp.verified ? "secondary" : "outline"}>
                              {c.totp.verified ? "verified" : "unverified"}
                              {c.totp.deviceName ? ` · ${c.totp.deviceName}` : ""}
                            </Badge>
                          ) : (
                            "—"
                          )}
                        </TableCell>
                        <TableCell className="text-muted-foreground">{fmtDateTime(c.createdAt)}</TableCell>
                        <TableCell>
                          <Button
                            variant="ghost"
                            size="icon-sm"
                            aria-label={`Delete ${c.type ?? ""} credential`}
                            disabled={!c.id}
                            onClick={() => setCredToDelete(c)}
                          >
                            <Trash2 className="size-4 text-muted-foreground" />
                          </Button>
                        </TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              </Card>
            )}
          </div>
        </div>
      )}


      {/* Delete credential confirm */}
      <Dialog open={!!credToDelete} onOpenChange={(o) => !o && setCredToDelete(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Delete credential</DialogTitle>
            <DialogDescription>
              This removes the {credToDelete?.type?.toLowerCase() ?? ""} credential for {user?.email}. The user may no
              longer be able to sign in with it.
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setCredToDelete(null)}>
              Cancel
            </Button>
            <Button
              variant="destructive"
              disabled={deleteCredential.isPending}
              onClick={() => credToDelete?.id && deleteCredential.mutate(credToDelete.id)}
            >
              {deleteCredential.isPending ? "Deleting…" : "Delete credential"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* End all keys confirm */}
      <Dialog open={endKeysOpen} onOpenChange={setEndKeysOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>End all keys</DialogTitle>
            <DialogDescription>
              Every personal API key, project token, sandbox key and registry token of {user?.email ?? "this user"} stops
              working. This cannot be undone. The user can still sign in and make new ones: to stop that, disable the
              account in the identity provider first. Service accounts belong to their project and keep working.
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setEndKeysOpen(false)}>
              Cancel
            </Button>
            <Button variant="destructive" disabled={endKeys.isPending} onClick={() => endKeys.mutate()}>
              {endKeys.isPending ? "Ending…" : "End all keys"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Delete confirm */}
      <Dialog open={deleteOpen} onOpenChange={setDeleteOpen}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>Delete user</DialogTitle>
            <DialogDescription>
              This permanently deletes {user?.email ?? "this user"} and removes them from every
              organization and project. Their sign-ins, personal API keys, project tokens, sandbox keys and registry
              tokens stop working. The only owner of an organization, or an owner of a project, cannot be deleted.
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setDeleteOpen(false)}>
              Cancel
            </Button>
            <Button variant="destructive" disabled={deleteUser.isPending} onClick={() => deleteUser.mutate()}>
              {deleteUser.isPending ? "Deleting…" : "Delete user"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  )
}
