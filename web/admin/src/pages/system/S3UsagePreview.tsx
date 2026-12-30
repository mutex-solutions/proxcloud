import { useState } from "react"
import { Button } from "@/components/ui/button"
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table"
import { useAdminGet } from "@/lib/hooks"

type Counts = { requestsA: string; requestsB: string; gatewayResponseBytes: string }
type Preview = { ledgerAvailable: boolean; observed: Counts; unattributed: Counts }

export function S3UsagePreview({ id }: { id: string }) {
  const [month, setMonth] = useState(() => new Date().toISOString().slice(0, 7))
  const valid = /^\d{4}-(0[1-9]|1[0-2])$/.test(month) && month >= "1970-01"
  const q = useAdminGet<Preview>(`/admin/service/${encodeURIComponent(id)}/s3-usage-preview?month=${encodeURIComponent(month)}`, valid)
  return (
    <Card className="mt-4">
      <CardHeader><CardTitle>Gateway usage preview</CardTitle></CardHeader>
      <CardContent className="grid gap-3">
        <p className="text-sm text-muted-foreground">
          Observed successful bucket requests, by request start in UTC. GET response bytes are HAProxy’s %B counter,
          not object payload bytes. Missing logs are not estimated. These totals do not change invoices.
        </p>
        <div className="flex flex-wrap items-center gap-2">
          <Label htmlFor="s3-preview-month">UTC month</Label>
          <Input id="s3-preview-month" className="w-44" type="month" min="1970-01" value={month} onChange={(e) => setMonth(e.target.value)} />
          <Button variant="outline" disabled={!valid || q.isFetching} onClick={() => void q.refetch()}>Refresh</Button>
        </div>
        {!valid ? <p>Select a month from January 1970 onward.</p> : q.isError ? <p role="alert">Could not read this month’s usage preview.</p>
          : !q.data ? <p>Loading gateway counters…</p> : !q.data.ledgerAvailable ? <p>The gateway usage ledger has not been initialized.</p>
          : <Table>
            <TableHeader><TableRow><TableHead>Scope</TableHead><TableHead>Class A</TableHead><TableHead>Class B</TableHead><TableHead>GET response bytes</TableHead></TableRow></TableHeader>
            <TableBody>
              <CountsRow label="All observed" counts={q.data.observed} />
              <CountsRow label="Of which, no unique owner" counts={q.data.unattributed} />
            </TableBody>
          </Table>}
      </CardContent>
    </Card>
  )
}

function CountsRow({ label, counts }: { label: string; counts: Counts }) {
  return <TableRow><TableCell>{label}</TableCell><TableCell>{counts.requestsA}</TableCell><TableCell>{counts.requestsB}</TableCell><TableCell>{counts.gatewayResponseBytes}</TableCell></TableRow>
}
