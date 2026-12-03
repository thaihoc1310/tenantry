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
import { execFileSync } from 'node:child_process'
import { existsSync, mkdirSync, readFileSync } from 'node:fs'
import path from 'node:path'
import { expect, test } from '@playwright/test'
import { cleanupAfterAll, kubectl, kubectlIn, onCleanup, workspaceOrganization } from './support'

const repo = path.resolve(process.cwd(), '..') // e2e.sh runs Playwright in web/
const env = (name: string) => {
  const v = process.env[name]
  if (!v) throw new Error(`${name} is not set`)
  return v
}

cleanupAfterAll()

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
