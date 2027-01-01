import { existsSync, readFileSync } from 'node:fs'
import { isAbsolute, join, resolve } from 'node:path'
import { pathToFileURL } from 'node:url'

// Trusted local checkouts only. Select the file before evaluating anything:
// a failed import must never re-run initialization through another entry.
function entry(directory) {
  if (!isAbsolute(directory)) throw new Error('expected an absolute package directory')
  const manifest = JSON.parse(readFileSync(join(directory, 'package.json'), 'utf8'))
  const candidates = [
    manifest.exports?.['./server'], manifest.main, manifest.exports?.['.'], manifest.exports,
    'index.ts', 'index.tsx', 'index.js', 'index.mjs', 'index.cjs',
  ]
  for (const target of candidates) {
    if (typeof target !== 'string' || !target) continue
    const file = resolve(directory, target)
    if (existsSync(file)) return pathToFileURL(file).href
  }
  throw new Error('no usable package entry')
}

// Input: packageDir (absolute), options (optional factory options). Omit provider
// for discovery; otherwise supply provider (JS ID), auth (synthetic snapshot),
// path (suffix of loader.baseURL), body (JSON object), and optional headers.
// Only the module is cached. Each call owns its factories and loader closures.
export async function run(input, signal) {
  signal.throwIfAborted()
  const mod = await import(entry(input.packageDir))
  const exports = mod.default?.id && typeof mod.default.server === 'function'
    ? [['default', mod.default]] : Object.entries(mod)
  const directory = process.cwd()
  const providers = new Map()
  const tools = []
  for (const [name, value] of exports) {
    if (name === '_internal') continue
    const factory = typeof value === 'function' ? value : value?.server
    if (typeof factory !== 'function') continue
    const hooks = await factory({ directory, worktree: directory }, input.options ?? {})
    const id = hooks?.auth?.provider
    if (id) {
      if (providers.has(id)) throw new Error('ambiguous provider')
      providers.set(id, hooks)
    }
    if (hooks?.tool) tools.push(...Object.keys(hooks.tool))
  }
  if (input.provider === undefined) return Response.json({ providers: [...providers.keys()], tools })
  const hooks = providers.get(input.provider)
  const auth = hooks?.auth
  if (input.operation === 'models') {
    const models = await hooks.provider.models({models:{}}, {auth:input.auth})
    if (models[Symbol.for('magpie.fellBack')]) throw new Error('non-authoritative catalog')
    return Response.json(Object.keys(models))
  }
  if (input.operation === 'refresh') return Response.json(await auth.refresh(input.auth))
  if (!auth?.loader) throw new Error('missing provider loader')
  const loader = await auth.loader(async () => input.auth)
  if (!loader?.baseURL || typeof loader.fetch !== 'function') throw new Error('unsupported loader result')
  signal.throwIfAborted()
  const out = {headers:{}}
  await hooks['chat.headers']?.({
    sessionID:input.session ?? '', model:{id:input.body.model, providerID:input.provider}
  }, out)
  return loader.fetch(loader.baseURL + input.path, {
    method: 'POST', headers: { 'content-type': 'application/json', ...input.headers, ...out.headers },
    body: JSON.stringify(input.body), signal,
  })
}
