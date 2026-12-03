// What the load runs share (load.spec.ts, bench.spec.ts): Postgres
// connections, the platform's metrics, and the API's own percentiles from
// its request-duration histogram.
import { expect, type Browser } from '@playwright/test'
import { api, deleteWorkspace, kubectl, member, onCleanup, succeeded, until, workspaceOrganization } from './support'

// Client connections to Postgres against its max_connections.
export function postgres() {
  const out = kubectl(
    '-n',
    'tenantry-system',
    'exec',
    'postgres-0',
    '--',
    'sh',
    '-c',
    `psql -U "\${POSTGRES_USER:-postgres}" -d "\${POSTGRES_DB:-tenantry}" -At -F ' ' -c ` +
      `"SELECT current_setting('max_connections'), count(*) FROM pg_stat_activity WHERE backend_type = 'client backend'"`,
  )
  const [max, used] = out.trim().split(' ').map(Number)
  return { max: max!, used: used! }
}

// The tenantry_* samples of a platform Service's /metrics; histogram buckets
// left out but for the API's request durations.
export function scrape(service: string) {
  const text = kubectl('get', '--raw', `/api/v1/namespaces/tenantry-system/services/${service}:metrics/proxy/metrics`)
  const out: Record<string, number> = {}
  for (const line of text.split('\n')) {
    if (!line.startsWith('tenantry_')) continue
    if (line.includes('_bucket{') && !line.startsWith(`${DURATION}_bucket{`)) continue
    const i = line.lastIndexOf(' ')
    out[line.slice(0, i)] = Number(line.slice(i + 1))
  }
  return out
}

export const DURATION = 'tenantry_api_request_duration_seconds'

// The API's p95 per route and method between two scrapes, interpolated in
// its buckets as Prometheus' histogram_quantile does; past the last bucket
// it says ">5000".
export function serverP95(first: Record<string, number>, last: Record<string, number>) {
  const routes = new Map<string, [number, number][]>()
  for (const [key, v] of Object.entries(last)) {
    const m = new RegExp(`^${DURATION}_bucket\\{(.*),le="([^"]+)"\\}$`).exec(key)
    if (!m) continue
    const le = m[2] === '+Inf' ? Infinity : Number(m[2])
    const route = m[1]!.replace(/(\w+)="([^"]*)"/g, '$1=$2')
    routes.set(route, [...(routes.get(route) ?? []), [le, v - (first[key] ?? 0)]])
  }
  const out: Record<string, { requests: number; p95ms: number | string }> = {}
  for (const [route, buckets] of routes) {
    buckets.sort((a, b) => a[0] - b[0])
    const total = buckets.at(-1)![1]
    if (!total) continue
    const rank = 0.95 * total
    let [prevLe, prevN] = [0, 0]
    for (const [le, n] of buckets) {
      if (n >= rank) {
        out[route] = {
          requests: total,
          p95ms:
            le === Infinity
              ? `>${prevLe * 1000}`
              : Math.round((prevLe + ((le - prevLe) * (rank - prevN)) / (n - prevN || 1)) * 1000),
        }
        break
      }
      ;[prevLe, prevN] = [le, n]
    }
  }
  return out
}

// The API's request-duration histogram summed over every API Pod, each
// scraped on its own (through the Service, a scrape lands on one replica
// at random). Keyed by Pod too, so a restart between two scrapes shows.
export function scrapeApiPods() {
  const pods = kubectl('-n', 'tenantry-system', 'get', 'pod', '-l', 'app.kubernetes.io/component=api', '-o', 'name')
    .trim()
    .split('\n')
    .filter(Boolean)
    .map((p) => p.replace('pod/', ''))
  const sum: Record<string, number> = {}
  for (const pod of pods) {
    const text = kubectl('get', '--raw', `/api/v1/namespaces/tenantry-system/pods/${pod}:9090/proxy/metrics`)
    for (const line of text.split('\n')) {
      if (!line.startsWith(`${DURATION}_bucket{`)) continue
      const i = line.lastIndexOf(' ')
      sum[line.slice(0, i)] = (sum[line.slice(0, i)] ?? 0) + Number(line.slice(i + 1))
    }
  }
  return { pods, buckets: sum }
}

// Quantiles (0..1) of the API's request durations between two scrapes of
// its buckets, all routes together, in ms, interpolated in the buckets as
// Prometheus' histogram_quantile does; past the last bucket, ">last".
export function serverQuantiles(first: Record<string, number>, last: Record<string, number>, qs: number[]) {
  const byLe = new Map<number, number>()
  for (const [key, v] of Object.entries(last)) {
    const m = new RegExp(`^${DURATION}_bucket\\{.*le="([^"]+)"\\}$`).exec(key)
    if (!m) continue
    const le = m[1] === '+Inf' ? Infinity : Number(m[1])
    byLe.set(le, (byLe.get(le) ?? 0) + v - (first[key] ?? 0))
  }
  const buckets = [...byLe].sort((a, b) => a[0] - b[0])
  const total = buckets.at(-1)?.[1] ?? 0
  const out: { requests: number } & Record<string, number | string> = { requests: total }
  for (const q of qs) {
    const rank = q * total
    let [prevLe, prevN] = [0, 0]
    for (const [le, n] of buckets) {
      if (total && n >= rank) {
        out[`p${Math.round(q * 100)}ms`] =
          le === Infinity
            ? `>${prevLe * 1000}`
            : Math.round((prevLe + ((le - prevLe) * (rank - prevN)) / (n - prevN || 1)) * 1000 * 10) / 10
        break
      }
      ;[prevLe, prevN] = [le, n]
    }
  }
  return out
}

// loadOrganization makes what test/load/api.js works on: an organization of
// people OrgAdmins (a binding's role is theirs to change), a group whose role
// is toggled, and small Shared Workspaces; all removed by cleanUp. It returns
// the fixture api.js reads, sessions included.
export async function loadOrganization(
  browser: Browser,
  portal: string,
  prefix: string,
  workspaces: number,
  people: number,
) {
  // An organization of OrgAdmins (a binding's role is theirs to change),
  // a group whose role is toggled, and small Shared Workspaces.
  const { owner, slug, admins } = await workspaceOrganization(browser, prefix, workspaces, 5, people + 2) // + room for the probe's invitations
  const g = await api(owner.page, 'POST', `/organizations/${slug}/groups`, { name: 'toggled' }, crypto.randomUUID())
  expect(g.status, JSON.stringify(g.body)).toBe(201)
  const toggleGroupId = g.body.id as string
  await until('group toggled in Keycloak', async () => {
    const r = await api(owner.page, 'GET', `/organizations/${slug}/groups`)
    const t = (r.body.items as { id: string; syncStatus: string }[]).find((x) => x.id === toggleGroupId)
    return t?.syncStatus === 'Synced' ? true : undefined
  })
  const members = []
  for (let i = 0; i < people; i++) members.push(await member(browser, owner.page, slug, [], 'OrgAdmin'))

  const made: { id: string; operationId: string }[] = []
  for (let i = 1; i <= workspaces; i++) {
    const r = await api(
      owner.page,
      'POST',
      `/organizations/${slug}/workspaces`,
      {
        slug: `l${i}`,
        displayName: `Load ${i}`,
        clusterId: 'cluster-a',
        compute: { mode: 'Shared', sharedPoolId: 'shared-general' },
        resources: {
          requestsCpu: '100m',
          requestsMemory: '128Mi',
          limitsCpu: '200m',
          limitsMemory: '256Mi',
          pods: 4,
          requestsStorage: '1Gi',
          namespaceQuota: 1,
        },
        namespaces: [],
        bindings: [
          { groupId: admins.id, role: 'TenantOwner' },
          { groupId: toggleGroupId, role: 'Viewer' },
        ],
      },
      crypto.randomUUID(),
    )
    expect(r.status, JSON.stringify(r.body)).toBe(202)
    const id = r.body.workspace.id as string
    onCleanup(`workspace l${i}`, () => deleteWorkspace(owner.page, id, `l${i}`, `${slug}-l${i}`))
    made.push({ id, operationId: r.body.operation.id })
  }
  for (const w of made) await succeeded(owner.page, w.operationId)

  // The members' sessions, for k6 only: never printed.
  const users = []
  for (const m of members) {
    const cookies = await m.page.context().cookies(portal)
    const csrf = cookies.find((c) => c.name === '__Host-tenantry_csrf')?.value
    expect(csrf, 'a CSRF cookie').toBeTruthy()
    users.push({ cookie: cookies.map((c) => `${c.name}=${c.value}`).join('; '), csrf: decodeURIComponent(csrf!) })
  }
  // Open portal pages poll the API (every 15 s): close them, so the API
  // serves k6 alone. The owner's page stays on the portal's origin, idle,
  // for the cleanup's calls; the sessions live on in the API.
  for (const m of members) await m.page.close()
  await owner.page.goto(`${portal.replace(/\/$/, '')}/api/v1/me`)
  return { portal: portal.replace(/\/$/, ''), org: slug, toggleGroupId, users, workspaces: made }
}
