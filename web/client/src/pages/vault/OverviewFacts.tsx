import { formatMoney } from '@/lib/chart-format'
import { timeAgo } from '@/lib/format'
import type { Overview } from './client'

// Rates are stored per hour. People compare them by the 730-hour month that the operator enters.
const monthly = (hour: string, currency?: string) => formatMoney(Number(hour) * 730, currency)

function At({time}: {time: string}) {
  return <time dateTime={time}>{new Date(time).toLocaleString()} ({timeAgo(time)})</time>
}

// Numbers and times only. A switched-off location reports none of them, so nothing is claimed about it.
export function OverviewFacts({info}: {info: Overview}) {
  if (info.voters === undefined) return null
  const {price} = info, ready = info.state === 'ready'
  return <section className="space-y-3 rounded-md border p-4 text-sm" aria-label="Vault overview">
    <dl className="grid gap-x-4 gap-y-1 sm:grid-cols-[auto_1fr]">
      <dt className="text-muted-foreground">Price</dt><dd>{price
        ? `${monthly(price.secretHour, price.currency)} per secret path and ${monthly(price.keyHour, price.currency)} per Transit key for 730 hours. Only completed hours are billed.`
        : 'No price applies here. Nothing is charged.'}</dd>
      {!ready && <><dt className="text-muted-foreground">Limits</dt><dd>{info.secretLimit} secret paths and {info.keyLimit} Transit keys</dd></>}
      {ready && <><dt className="text-muted-foreground">Usage measured</dt><dd>{info.measuredAt ? <At time={info.measuredAt} /> : 'Not yet'}{info.measuredStale && <strong> Late</strong>}</dd></>}
      <dt className="text-muted-foreground">Last backup</dt><dd>{info.backupAt ? <At time={info.backupAt} /> : 'None yet'}{info.backupStale && <strong> The next backup is late.</strong>}</dd>
      {info.nextLoginExpiry && <><dt className="text-muted-foreground">Next login expiry</dt><dd><time dateTime={info.nextLoginExpiry}>{new Date(info.nextLoginExpiry).toLocaleString()}</time></dd></>}
    </dl>
    {info.voters === 1 && <p><strong>One server.</strong> Vault here is unavailable while that server is down, and a lost disk goes back to the last backup.</p>}
    <p>{info.state !== 'review' && 'People with Vault read in this project and the workloads you give a login can read the data. '}The people who run this platform must be trusted: they could obtain it too.</p>
  </section>
}
