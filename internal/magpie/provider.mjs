import { pathToFileURL } from 'node:url'
import { entry, factories } from './supervisor.mjs'

// Input: packageDir (absolute), options (optional factory options). Omit provider
// for discovery; otherwise supply provider (JS ID), auth (synthetic snapshot),
// path (suffix of loader.baseURL), body (JSON object), and optional headers.
// Only the module is cached. Each call owns its factories and loader closures.
export async function run(input, signal) {
  signal.throwIfAborted()
  const mod = await import(pathToFileURL(entry(input.packageDir)).href)
  const directory = process.cwd()
  const providers = new Map()
  const tools = []
  for (const factory of factories(mod)) {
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
