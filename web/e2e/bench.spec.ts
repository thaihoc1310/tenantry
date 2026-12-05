// A1 of the benchmark: Shared Workspaces made one at a time through the
// Platform API, timed on a runner machine next to the cluster (its LAN), not
// from here. Not part of make e2e: skipped unless BENCH=a1 (make bench-a1).
//
// This spec makes what the runner needs and nothing more: an Organization
// with an owner who signed up like anyone (the session is theirs), the
// read-only watcher of test/load/a1-reader.yaml and its token. It copies
// test/load/a1.py, the token and the session to the runner over ssh (stdin,
// files 0600), starts the run there as a transient systemd unit (it survives
// a dropped ssh), follows it, fetches items.csv, meta.json and runner.log,
// and removes the secrets, the watcher and the Organization again.
//
//   BENCH_RUNNER     ssh host of the runner (required)
//   BENCH_APISERVER  the API server as the runner reaches it, https://…:6443 (required)
//   BENCH_OUT        local directory for the results, <BENCH_OUT>/<rep>/ (required;
//                    not in this repo: the raw data names hosts)
//   BENCH_REP        name of this repetition (default: the time)
//   BENCH_N          Workspaces (default 40); BENCH_PREFIX_LENGTH (default 26)
//
// The runner must resolve the portal's name to the cluster's LAN address
// itself (/etc/hosts), or the requests go out to the public address and back.
//
// The Workspaces take /BENCH_PREFIX_LENGTH blocks from onboarding-pod-network,
// which allows /24 only outside a run: the spec allows the length for the run
// and puts the pool's lengths back afterwards, whatever the outcome.
import { execFileSync } from 'node:child_process'
import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import path from 'node:path'
import { type Browser, expect, type Page, test } from '@playwright/test'
import { loadOrganization, postgres, serverQuantiles } from './loadkit'
import {
  adminPassword,
  api,
  cleanupAfterAll,
  kubectl,
  kubectlIn,
  logIn,
  onCleanup,
  workspaceOrganization,
} from './support'

const repo = path.resolve(process.cwd(), '..') // e2e.sh runs Playwright in web/
const env = (name: string) => {
  const v = process.env[name]
  if (!v) throw new Error(`${name} is not set`)
  return v
}

cleanupAfterAll()

const podNetwork = '/admin/clusters/cluster-a/network-pools/onboarding-pod-network'

// allowPrefix lets onboarding-pod-network hand out /prefix blocks until the
// cleanup, which restores the lengths it allowed before (blocks given meanwhile
// stay: lengths only bind blocks given later). It fails before any Workspace
// is made if the pool still does not allow /prefix.
async function allowPrefix(browser: Browser, prefix: number) {
  const allowed = async (admin: Page) => {
    const r = await api(admin, 'GET', '/admin/clusters/cluster-a/network-pools')
    expect(r.status, JSON.stringify(r.body)).toBe(200)
    const pool = r.body.items.find((p: { id: string }) => p.id === 'onboarding-pod-network')
    expect(pool, 'network pool onboarding-pod-network').toBeTruthy()
    return pool.allowedPrefixLengths as number[]
  }
  const admin = await logIn(browser, 'admin', adminPassword(), '/admin/organizations')
  const before = await allowed(admin)
  if (!before.includes(prefix)) {
    onCleanup(`onboarding-pod-network back to /${before.join(', /')}`, async () => {
      // A fresh session: the run may outlast the first one.
      const again = await logIn(browser, 'admin', adminPassword(), '/admin/organizations')
      const r = await api(again, 'PATCH', podNetwork, { allowedPrefixLengths: before })
      expect(r.status, JSON.stringify(r.body)).toBe(200)
      await again.context().close()
    })
    const lengths = [...before, prefix].sort((a, b) => a - b)
    const r = await api(admin, 'PATCH', podNetwork, { allowedPrefixLengths: lengths })
    expect(r.status, JSON.stringify(r.body)).toBe(200)
    console.log(`A1: onboarding-pod-network allows /${lengths.join(', /')} for the run (was /${before.join(', /')})`)
  }
  const now = await allowed(admin)
  await admin.context().close()
  expect(
    now,
    `onboarding-pod-network must allow /${prefix} (BENCH_PREFIX_LENGTH) or the run stops at its first Workspace`,
  ).toContain(prefix)
}

test('A1: Shared Workspaces one at a time, timed on the runner', async ({ browser }) => {
  test.skip(process.env.BENCH !== 'a1', 'set BENCH=a1 (make bench-a1)')
  test.setTimeout(6 * 60 * 60_000)
  const runner = env('BENCH_RUNNER')
  const apiserver = env('BENCH_APISERVER')
  const stamp = new Date().toISOString().replace(/[:.]/g, '-').slice(0, 19)
  const rep = process.env.BENCH_REP ?? stamp
  const out = path.join(env('BENCH_OUT'), rep)
  expect(existsSync(out), `${out} exists already`).toBe(false)
  const n = Number(process.env.BENCH_N ?? 40)
  const portal = test.info().project.use.baseURL!.replace(/\/$/, '')
  await allowPrefix(browser, Number(process.env.BENCH_PREFIX_LENGTH ?? 26))

  const ssh = (cmd: string, input = '') =>
    execFileSync('ssh', ['-o', 'BatchMode=yes', runner, cmd], {
      input,
      encoding: 'utf8',
      stdio: ['pipe', 'pipe', 'pipe'],
    })
  const dir = `/root/bench/a1/${stamp}`
  const unit = `bench-a1-${stamp.toLowerCase()}`

  // Who makes the Workspaces: an owner bound as TenantOwner through the group admins.
  const { owner, slug, admins } = await workspaceOrganization(browser, 'e2ebench', 2, 5, 5)
  const cookies = await owner.page.context().cookies(portal)
  const csrf = cookies.find((c) => c.name === '__Host-tenantry_csrf')?.value
  expect(csrf, 'a CSRF cookie').toBeTruthy()
  const fixture = JSON.stringify({
    org: slug,
    groupId: admins.id,
    cookie: cookies.map((c) => `${c.name}=${c.value}`).join('; '),
    csrf: decodeURIComponent(csrf!),
  })

  // The watcher, its token, and the cluster's CA (public).
  const reader = readFileSync(path.join(repo, 'test/load/a1-reader.yaml'), 'utf8')
  onCleanup('the A1 watcher', async () => {
    kubectlIn(reader, 'delete', '-f', '-', '--ignore-not-found', '--wait=false')
  })
  kubectlIn(reader, 'apply', '-f', '-')
  const token = kubectl('-n', 'bench-a1', 'create', 'token', 'a1-reader', '--duration', '12h').trim()
  const ca = Buffer.from(
    kubectl('config', 'view', '--raw', '--minify', '-o', 'jsonpath={.clusters[0].cluster.certificate-authority-data}'),
    'base64',
  ).toString()

  // What ran: the images on the lab and this checkout.
  const image = (ns: string, deploy: string) =>
    kubectl('-n', ns, 'get', 'deploy', deploy, '-o', 'jsonpath={.spec.template.spec.containers[0].image}').trim()
  const meta = {
    exp: 'A1',
    config: 'lab',
    rep,
    commit: execFileSync('git', ['rev-parse', 'HEAD'], { cwd: repo, encoding: 'utf8' }).trim(),
    images: {
      api: image('tenantry-system', 'tenantry-api'),
      provisioning: image('tenantry-system', 'tenantry-worker-provisioning'),
      operator: image('tenantry-operator', 'tenantry-operator'),
    },
    // The operator's load before the run: PlatformWorkspaces already on the cluster.
    workspaces_at_start: kubectl('get', 'platformworkspaces', '-A', '-o', 'name').split('\n').filter(Boolean).length,
    org: slug,
  }

  // To the runner: the script, then the secrets, never on a command line.
  onCleanup('the run on the runner', async () => {
    ssh(`systemctl stop ${unit} 2>/dev/null; rm -f ${dir}/token ${dir}/fixture.json`)
  })
  ssh(`umask 077; mkdir -p ${dir} && cat > ${dir}/a1.py`, readFileSync(path.join(repo, 'test/load/a1.py'), 'utf8'))
  ssh(`umask 077; cat > ${dir}/ca.crt`, ca)
  ssh(`umask 077; cat > ${dir}/token`, token)
  ssh(`umask 077; cat > ${dir}/fixture.json`, fixture)
  ssh(`cat > ${dir}/meta.in.json`, JSON.stringify(meta))
  const args = [
    `--portal ${portal}`,
    `--apiserver ${apiserver}`,
    `--ca ${dir}/ca.crt`,
    `--token ${dir}/token`,
    `--fixture ${dir}/fixture.json`,
    `--out ${dir}`,
    `--n ${n}`,
    `--prefix-length ${Number(process.env.BENCH_PREFIX_LENGTH ?? 26)}`,
    `--meta ${dir}/meta.in.json`,
  ].join(' ')
  ssh(
    `systemd-run --unit ${unit} --collect -p WorkingDirectory=${dir} ` +
      `sh -c "python3 -u ${dir}/a1.py ${args} > ${dir}/runner.log 2>&1; echo \\$? > ${dir}/exit"`,
  )
  console.log(`A1 ${rep}: ${n} Workspaces of ${slug} on ${runner}, unit ${unit}`)

  // Follow it: the runner's last line every 30 s.
  let last = ''
  for (;;) {
    await new Promise((r) => setTimeout(r, 30_000))
    let state = ''
    try {
      state = ssh(`cat ${dir}/exit 2>/dev/null; echo; tail -n 1 ${dir}/runner.log 2>/dev/null`)
    } catch (e) {
      console.log(`A1: ssh to ${runner} failed (${String(e).slice(0, 120)}); the run goes on there`)
      continue
    }
    const [code, line] = state.split('\n')
    if (line && line !== last) console.log(`A1: ${(last = line)}`)
    if (code) {
      mkdirSync(out, { recursive: true })
      execFileSync('sh', [
        '-c',
        `ssh -o BatchMode=yes ${runner} 'tar -C ${dir} -cf - items.csv meta.json runner.log' | tar -C "${out}" -xf -`,
      ])
      ssh(`rm -f ${dir}/token ${dir}/fixture.json`)
      console.log(`A1 ${rep}: exit ${code}; results in ${out}`)
      expect(code, 'a1.py exit code (2: the run stopped; see runner.log)').toBe('0')
      break
    }
  }
})

// F1 and F2 of the benchmark: test/load/api.js at levels of VUs (MODE=levels),
// k6 on the runner pinned to one CPU (taskset -c 1: the runner also serves
// Postgres' NFS volume), BENCH_REPS repetitions on one organization. Skipped
// unless BENCH=f1 (the API at 1 replica) or BENCH=f2 (2); the replicas are
// set beforehand with helm, this checks them and changes nothing.
//
//   BENCH_RUNNER, BENCH_OUT   as for A1; results in <BENCH_OUT>/<rep>/
//   BENCH_APISERVER           the API server as the runner reaches it
//   BENCH_REPS                repetitions (default 3 for f1, 2 for f2)
//   BENCH_LEVELS              VUs (default 10,25,50,100,150,200,300)
//   BENCH_RAMP_S, BENCH_HOLD_S  per level (default 60, 180)
//
// Everything runs on the runner, so this machine may sleep without a hole in
// the data: k6, its /proc/stat every 5 s, and test/load/sampler.py (Postgres
// connections, k6 stopped past 80 %; kubectl top; the API's duration buckets
// at each hold's start and end, every API Pod on its own) with a 12 h token
// of test/load/f-sampler.yaml. Each rep writes levels.csv, one row per
// level's hold: client and server percentiles, throughput, errors, 429/409,
// Postgres, API CPU and memory, the runner's CPU and iowait; a hold with the
// runner over 80 % CPU or 20 % iowait is marked runner_bound (not evidence
// about the API).
test('F1/F2: the platform API at levels of VUs, k6 on the runner', async ({ browser }) => {
  const mode = process.env.BENCH
  test.skip(mode !== 'f1' && mode !== 'f2', 'set BENCH=f1 or BENCH=f2 (make bench-f1, bench-f2)')
  test.setTimeout(10 * 60 * 60_000)
  const runner = env('BENCH_RUNNER')
  const apiserver = env('BENCH_APISERVER')
  const outRoot = env('BENCH_OUT')
  const reps = Number(process.env.BENCH_REPS ?? (mode === 'f1' ? 3 : 2))
  const levels = (process.env.BENCH_LEVELS ?? '10,25,50,100,150,200,300').split(',').map(Number)
  const ramp = Number(process.env.BENCH_RAMP_S ?? 60)
  const hold = Number(process.env.BENCH_HOLD_S ?? 180)
  const replicas = mode === 'f1' ? 1 : 2
  const portal = test.info().project.use.baseURL!.replace(/\/$/, '')
  const stamp = new Date().toISOString().replace(/[:.]/g, '-').slice(0, 19)
  const repNames = Array.from({ length: reps }, (_, i) => `${process.env.BENCH_REP_PREFIX ?? 'r'}${i + 1}`)
  for (const r of repNames) expect(existsSync(path.join(outRoot, r)), `${outRoot}/${r} exists already`).toBe(false)

  const deploy = JSON.parse(kubectl('-n', 'tenantry-system', 'get', 'deploy', 'tenantry-api', '-o', 'json')) as {
    spec: { replicas: number; template: { spec: { containers: { image: string }[] } } }
    status: { readyReplicas?: number }
  }
  expect([deploy.spec.replicas, deploy.status.readyReplicas], 'API replicas (set with helm before)').toEqual([
    replicas,
    replicas,
  ])
  const ssh = (cmd: string, input = '') =>
    execFileSync('ssh', ['-o', 'BatchMode=yes', runner, cmd], {
      input,
      encoding: 'utf8',
      stdio: ['pipe', 'pipe', 'pipe'],
    })
  const k6Version = ssh('k6 version').trim()
  const before = postgres()
  if (before.used > 0.8 * before.max) throw new Error('Postgres is past 80 % of its connections already')

  const fixture = await loadOrganization(browser, portal, 'e2ebench', 4, 10)
  const base = `/root/bench/${mode}/${stamp}`
  onCleanup('the sessions and the token on the runner', async () => {
    ssh(`systemctl stop 'bench-${mode}-*' 2>/dev/null; rm -f ${base}/fixture.json ${base}/kubeconfig`)
  })
  ssh(`umask 077; mkdir -p ${base} && cat > ${base}/fixture.json`, JSON.stringify(fixture))
  ssh(`cat > ${base}/api.js`, readFileSync(path.join(repo, 'test/load/api.js'), 'utf8'))
  ssh(`cat > ${base}/sampler.py`, readFileSync(path.join(repo, 'test/load/sampler.py'), 'utf8'))

  // The sampler's access: test/load/f-sampler.yaml, a 12 h token, a kubeconfig on the runner.
  const rbac = readFileSync(path.join(repo, 'test/load/f-sampler.yaml'), 'utf8')
  onCleanup('the sampler access', async () => {
    kubectlIn(rbac, 'delete', '-f', '-', '--ignore-not-found', '--wait=false')
  })
  kubectlIn(rbac, 'apply', '-f', '-')
  const token = kubectl('-n', 'bench-f', 'create', 'token', 'sampler', '--duration', '12h').trim()
  const ca = kubectl(
    'config',
    'view',
    '--raw',
    '--minify',
    '-o',
    'jsonpath={.clusters[0].cluster.certificate-authority-data}',
  )
  ssh(
    `umask 077; cat > ${base}/kubeconfig`,
    JSON.stringify({
      apiVersion: 'v1',
      kind: 'Config',
      clusters: [{ name: 'lab', cluster: { server: apiserver, 'certificate-authority-data': ca.trim() } }],
      users: [{ name: 'sampler', user: { token } }],
      contexts: [{ name: 'lab', context: { cluster: 'lab', user: 'sampler' } }],
      'current-context': 'lab',
    }),
  )

  const unitName = (rep: string, name: string) => `bench-${mode}-${stamp.toLowerCase()}-${rep}-${name}`
  const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms))
  // A transient unit on the runner; resolves with its exit code, written to <dir>/<name>.exit.
  const unitRun = async (dir: string, name: string, cmd: string) => {
    ssh(
      `systemd-run --unit ${unitName(path.basename(dir), name)} --collect -p WorkingDirectory=${dir} ` +
        `sh -c "${cmd}; echo \\$? > ${dir}/${name}.exit"`,
    )
    for (;;) {
      await sleep(10_000)
      try {
        const code = ssh(`cat ${dir}/${name}.exit 2>/dev/null || true`).trim()
        if (code) return Number(code)
      } catch (e) {
        console.log(`${mode}: ssh to ${runner} failed (${String(e).slice(0, 120)}); the run goes on there`)
      }
    }
  }
  const k6 = (dir: string, name: string, k6mode: string, summary: string, extra = '') =>
    `taskset -c 1 k6 run --summary-export ${dir}/${summary} -e MODE=${k6mode} -e FIXTURE=${base}/fixture.json ` +
    `${extra} ${base}/api.js > ${dir}/${name}.log 2>&1`

  for (const [ri, rep] of repNames.entries()) {
    if (ri > 0) await sleep(120_000) // the platform settles between repetitions
    const dir = `${base}/${rep}`
    const out = path.join(outRoot, rep)
    mkdirSync(out, { recursive: true })
    ssh(`mkdir -p ${dir}`)

    // The probe: a sound path before the load.
    const probe = await unitRun(dir, 'probe', k6(dir, 'probe', 'probe', 'probe.json'))
    if (probe !== 0) throw new Error(`${rep}: the probe failed (k6 exit ${probe}); see ${dir}/probe.log`)

    // The runner's CPU every 5 s, and the sampler, for as long as the load runs.
    const cpuUnit = unitName(rep, 'cpu')
    ssh(
      `systemd-run --unit ${cpuUnit} --collect sh -c ` +
        `'while :; do echo "$(date +%s.%N) $(grep ^cpu /proc/stat | tr "\\n" ";")"; sleep 5; done >> ${dir}/cpu.log'`,
    )
    const samplerUnit = unitName(rep, 'sampler')
    ssh(
      `systemd-run --unit ${samplerUnit} --collect -E KUBECONFIG=${base}/kubeconfig -p WorkingDirectory=${dir} ` +
        `sh -c "python3 -u ${base}/sampler.py --dir ${dir} --levels ${levels.join(',')} --ramp ${ramp} --hold ${hold} ` +
        `--k6-unit ${unitName(rep, 'k6')} > ${dir}/sampler.log 2>&1"`,
    )

    const t0 = Date.now()
    const extra = `-e LEVELS=${levels.join(',')} -e RAMP_S=${ramp} -e HOLD_S=${hold}`
    const code = await unitRun(dir, 'k6', k6(dir, 'k6', 'levels', 'summary.json', extra))
    const t1 = Date.now()
    attempt(() => ssh(`systemctl stop ${cpuUnit}`))
    // The sampler ends by itself once k6 has: it takes the edges still owed first.
    for (let i = 0; i < 12 && ssh(`systemctl is-active ${samplerUnit} || true`).trim() === 'active'; i++)
      await sleep(5_000)
    attempt(() => ssh(`systemctl stop ${samplerUnit}`))
    execFileSync('sh', [
      '-c',
      `ssh -o BatchMode=yes ${runner} 'cd ${dir} && tar -cf - summary.json k6.log probe.json probe.log cpu.log ` +
        `metrics.jsonl edges.jsonl sampler.log $(ls stopped.json 2>/dev/null)' | tar -C "${out}" -xf -`,
    ])
    const jsonl = (file: string) =>
      readFileSync(path.join(out, file), 'utf8')
        .split('\n')
        .filter(Boolean)
        .map((l) => JSON.parse(l))
    const samples = jsonl('metrics.jsonl').map((s: { t: number; pg: object; top: unknown }) => ({
      t: s.t,
      pg: 'used' in s.pg ? (s.pg as { used: number; max: number }) : undefined,
      top: typeof s.top === 'string' ? s.top : undefined,
    }))
    const edges = jsonl('edges.jsonl')
    const stopped: string[] = existsSync(path.join(out, 'stopped.json'))
      ? JSON.parse(readFileSync(path.join(out, 'stopped.json'), 'utf8'))
      : []
    const started = Number(/scenario started at (\d+)/.exec(readFileSync(path.join(out, 'k6.log'), 'utf8'))?.[1] ?? 0)

    const rows = levelRows(levels, started, ramp, hold, out, samples, edges)
    writeFileSync(
      path.join(out, 'levels.csv'),
      [Object.keys(rows[0]!).join(','), ...rows.map((r) => Object.values(r).join(','))].join('\n') + '\n',
    )
    writeFileSync(
      path.join(out, 'meta.json'),
      JSON.stringify(
        {
          exp: mode!.toUpperCase(),
          config: `api-replicas-${replicas}`,
          rep,
          t_start: new Date(t0).toISOString(),
          t_end: new Date(t1).toISOString(),
          scenario_start_unix_ms: started,
          levels,
          ramp_s: ramp,
          hold_s: hold,
          k6: k6Version,
          k6_cpu_pinning: 'taskset -c 1 (the runner has 2 CPUs; the other is left to its NFS server)',
          runner_host: runner,
          server_side_sampled_on: `${runner} (test/load/sampler.py, token of test/load/f-sampler.yaml)`,
          api_replicas: replicas,
          rate_limit_note: 'writes are limited to 120 a minute per person per API replica (in memory)',
          members: fixture.users.length,
          workspaces: fixture.workspaces.length,
          org: fixture.org,
          commit: execFileSync('git', ['rev-parse', 'HEAD'], { cwd: repo, encoding: 'utf8' }).trim(),
          images: { api: deploy.spec.template.spec.containers[0]!.image },
          k6_exit: code,
          stopped,
        },
        null,
        2,
      ) + '\n',
    )
    console.log(`${mode} ${rep}: k6 exit ${code}; ${path.join(out, 'levels.csv')}`)
    for (const r of rows) console.log(`  ${JSON.stringify(r)}`)
    expect(stopped, 'stopped for Postgres connections').toEqual([])
    expect(code, 'k6 exit code (99: a threshold was crossed)').toBe(0)
  }
})

const attempt = <T>(f: () => T) => {
  try {
    return f()
  } catch (e) {
    return { error: String(e instanceof Error ? e.message : e).slice(0, 200) }
  }
}

// One row per level's hold, from k6's summary (client side), the histogram
// at the hold's edges (server side), the 15-s samples and the runner's CPU.
function levelRows(
  levels: number[],
  started: number,
  ramp: number,
  hold: number,
  out: string,
  samples: { t: number; pg?: { used: number; max: number }; top?: string }[],
  edges: { t: number; level: number; edge: 'start' | 'end'; buckets: Record<string, number> }[],
) {
  const summary =
    (
      attempt(() => JSON.parse(readFileSync(path.join(out, 'summary.json'), 'utf8'))) as {
        metrics?: Record<string, Record<string, number>>
      }
    ).metrics ?? {}
  // /proc/stat lines: "<unix s> cpu a b c …;cpu0 …;cpu1 …;"
  const cpu = (attempt(() => readFileSync(path.join(out, 'cpu.log'), 'utf8')) as string)
    .toString()
    .split('\n')
    .filter(Boolean)
    .map((line) => {
      const [t, rest] = [Number(line.slice(0, line.indexOf(' '))), line.slice(line.indexOf(' ') + 1)]
      const cpus = Object.fromEntries(
        rest
          .split(';')
          .filter(Boolean)
          .map((c) => {
            const [name, ...v] = c.trim().split(/\s+/)
            return [name!, v.slice(0, 8).map(Number)]
          }),
      )
      return { t: t * 1000, cpus }
    })
  const busy = (from: number, to: number, which: string) => {
    const inside = cpu.filter((c) => c.t >= from && c.t <= to && c.cpus[which])
    if (inside.length < 2) return { busy: NaN, iowait: NaN }
    const [a, b] = [inside[0]!.cpus[which]!, inside.at(-1)!.cpus[which]!]
    const d = b.map((x, i) => x - a[i]!)
    const total = d.reduce((s, x) => s + x, 0)
    // user nice system idle iowait irq softirq steal
    return { busy: (100 * (total - d[3]! - d[4]!)) / total, iowait: (100 * d[4]!) / total }
  }
  // kubectl top: "<pod> <cpu>m <mem>Mi" per line; the API Pods summed.
  const apiTop = (top = '') =>
    top
      .split('\n')
      .filter((l) => l.startsWith('tenantry-api-'))
      .map((l) => l.trim().split(/\s+/))
      .reduce((s, [, c, m]) => ({ cpu: s.cpu + parseInt(c!), mem: s.mem + parseInt(m!) }), { cpu: 0, mem: 0 })
  const r1 = (x: number) => (Number.isFinite(x) ? Math.round(x * 10) / 10 : '')

  return levels.map((level, i) => {
    const from = started + (i * (ramp + hold) + ramp) * 1000
    const to = started + (i + 1) * (ramp + hold) * 1000
    const at = `{level:${level},phase:hold}`
    const d = summary[`http_req_duration${at}`] ?? {}
    const reqs = summary[`http_reqs${at}`]?.count ?? 0
    const first = edges.find((e) => e.level === level && e.edge === 'start')
    const last = edges.find((e) => e.level === level && e.edge === 'end')
    const server = first && last ? serverQuantiles(first.buckets, last.buckets, [0.5, 0.95, 0.99]) : undefined
    const during = samples.filter((s) => s.t >= from && s.t <= to)
    // Gaps in the samples (this machine asleep, the network down): over 45 s, the hold is not sound.
    const times = [from, ...during.map((s) => s.t), to]
    const gap = Math.max(...times.slice(1).map((t, j) => t - times[j]!)) / 1000
    const top = during.map((s) => apiTop(s.top))
    const host = busy(from, to, 'cpu')
    const k6cpu = busy(from, to, 'cpu1')
    return {
      level,
      hold_start_unix_ms: started ? from : '',
      hold_end_unix_ms: started ? to : '',
      requests: reqs,
      rps: r1(reqs / hold),
      client_p50_ms: r1(d.med ?? NaN),
      client_p95_ms: r1(d['p(95)'] ?? NaN),
      client_p99_ms: r1(d['p(99)'] ?? NaN),
      client_max_ms: r1(d.max ?? NaN),
      errors_rate: summary[`errors${at}`]?.value ?? '',
      limited_429: summary[`limited_429${at}`]?.count ?? 0,
      busy_409: summary[`busy_409${at}`]?.count ?? 0,
      server_requests: server?.requests ?? '',
      // The scrapes' own times: the server's window is [start, end] of these, near the hold's.
      server_from_late_s: first ? r1((first.t - from) / 1000) : '',
      server_to_late_s: last ? r1((last.t - to) / 1000) : '',
      server_p50_ms: server?.p50ms ?? '',
      server_p95_ms: server?.p95ms ?? '',
      server_p99_ms: server?.p99ms ?? '',
      pg_conn_max: Math.max(0, ...during.map((s) => s.pg?.used ?? 0)),
      pg_max_connections: during.find((s) => s.pg)?.pg?.max ?? '',
      api_cpu_m_max: Math.max(0, ...top.map((t) => t.cpu)),
      api_mem_mi_max: Math.max(0, ...top.map((t) => t.mem)),
      samples: during.length,
      max_sample_gap_s: started ? r1(gap) : '',
      edges_ok: first && last ? 1 : 0,
      runner_cpu_pct: r1(host.busy),
      runner_iowait_pct: r1(host.iowait),
      runner_cpu1_pct: r1(k6cpu.busy),
      runner_bound: host.busy > 80 || host.iowait > 20 ? 1 : 0,
    }
  })
}
