import { AsyncLocalStorage } from 'node:async_hooks'
import { Console } from 'node:console'
import { mkdtempSync, readFileSync, realpathSync, statSync } from 'node:fs'
import http from 'node:http'
import { dirname, extname, isAbsolute, join, relative, resolve, sep } from 'node:path'
import { pathToFileURL } from 'node:url'

const protocol = 'cpa-bun/1'
const limit = 1 << 20

function inside(root, path) {
  const part = relative(root, path)
  if (!part || part === '..' || part.startsWith('..' + sep) || isAbsolute(part)) throw new Error('outside package')
  return path
}

// Select a single existing file before evaluation. A throwing import or factory
// must not repeat initialization through a lower-priority entry.
export function entry(directory, version) {
  if (!isAbsolute(directory)) throw new Error('expected an absolute package directory')
  const root = realpathSync(directory)
  const manifest = JSON.parse(readFileSync(inside(root, realpathSync(join(root, 'package.json'))), 'utf8'))
  if (version !== undefined && manifest.version !== version) throw new Error('package version mismatch')
  const pick = target => typeof target === 'string' ? target : target?.import ?? target?.default
  const candidates = [
    pick(manifest.exports?.['./server']), manifest.main, pick(manifest.exports?.['.']), manifest.exports,
    'index.ts', 'index.tsx', 'index.js', 'index.mjs', 'index.cjs',
  ]
  for (const target of candidates) {
    if (typeof target !== 'string' || !target.trim()) continue
    const name = target.trim()
    if (isAbsolute(name) || name.split(/[\\/]/).includes('..')) throw new Error('invalid package entry')
    const file = resolve(root, name)
    if (file === root) continue
    inside(root, file)
    if (statSync(file, {throwIfNoEntry:false})?.isFile()) return inside(root, realpathSync(file))
  }
  throw new Error('no usable package entry')
}

export function factories(mod) {
  const d = mod.default
  if (d && typeof d === 'object' && ('id' in d || 'server' in d || 'tui' in d)) {
    return typeof d.server === 'function' ? [d.server] : []
  }
  const found = new Set()
  for (const [name, value] of Object.entries(mod)) {
    if (name === '_internal') continue
    const factory = typeof value === 'function' ? value : value?.server
    if (typeof factory === 'function') found.add(factory)
  }
  return found
}

// Admit only the statically reachable local graph and the built-ins used for
// provider discovery. Check it before any module runs, then gate actual file
// loads too (including computed imports). This is not a JavaScript sandbox.
const builtins = new Set([
  'assert', 'buffer', 'crypto', 'events', 'fs', 'fs/promises', 'http', 'os', 'path',
  'path/posix', 'path/win32', 'stream', 'stream/web', 'string_decoder', 'timers',
  'timers/promises', 'url', 'util', 'util/types', 'zlib',
])
const admitted = new Map()
const scanners = new Map()
function admit(directory, file, locked) {
  const root = realpathSync(directory)
  const pending = [file]
  while (pending.length) {
    const path = inside(root, pending.pop())
    if (admitted.has(path)) continue
    const ext = extname(path)
    if (!/^\.(?:[mc]?[jt]s|[jt]sx|json)$/.test(ext)) throw new Error('unsupported module')
    const loader = ext.slice(1).replace(/^[mc]/, '')
    admitted.set(path, loader)
    if (loader === 'json') continue
    if (!scanners.has(loader)) scanners.set(loader, new Bun.Transpiler({loader, target:'bun'}))
    const text = readFileSync(path, 'utf8').replace(/^#![^\n]*/, '')
    for (const {path: spec} of scanners.get(loader).scanImports(text)) {
      if (builtins.has(spec.replace(/^node:/, ''))) continue
      if (spec.startsWith('./') || spec.startsWith('../')) {
        inside(root, resolve(dirname(path), spec))
        pending.push(realpathSync(Bun.resolveSync(spec, dirname(path))))
        continue
      }
      // Only store snapshots have a separately verified, lock-derived module tree.
      if (!locked || !/^(?:@[a-z0-9][a-z0-9._-]*\/)?[a-z0-9][a-z0-9._-]*(?:\/[a-zA-Z0-9_-][a-zA-Z0-9._-]*)*$/.test(spec)) throw new Error('external module')
      const module = realpathSync(Bun.resolveSync(spec, dirname(path)))
      pending.push(inside(join(root, 'node_modules'), module))
    }
  }
}

function unavailable() { throw new Error('unavailable in this operation') }

const scope = new AsyncLocalStorage()
const calls = new Map()
const sessions = new Map()
const concurrency = 32
let fetching = 0

// Never send exceptions from a plugin, validation function or upstream to Go.
class AccountFailure extends Error {
  #code
  constructor(code) {
    super(code)
    this.#code = code
  }
  get code() { return this.#code }
}
function fail(code) { throw new AccountFailure(code) }

function encode(frame) {
  const line = JSON.stringify(frame) + '\n'
  if (Buffer.byteLength(line) > limit) fail('oversized')
  return line
}

// Both Go HTTP adapters accept a buffered upload. Enforce their respective
// bounds even for streaming Request bodies, before encoding any wire frames.
async function upload(request, signal, maximum) {
  if (!request.body) return Buffer.alloc(0)
  const reader = request.body.getReader()
  const cancel = () => { reader.cancel().catch(() => {}) }
  signal.addEventListener('abort', cancel, {once:true})
  const chunks = []
  let size = 0
  try {
    for (;;) {
      const {done, value} = await reader.read()
      signal.throwIfAborted()
      if (done) break
      size += value.byteLength
      if (size > maximum) {
        cancel()
        fail('oversized')
      }
      if (value.byteLength) chunks.push(value)
    }
    return chunks.length === 1 ? Buffer.from(chunks[0].buffer, chunks[0].byteOffset, size) : Buffer.concat(chunks, size)
  } finally {
    signal.removeEventListener('abort', cancel)
    reader.releaseLock()
  }
}

function wireHeaders(headers, outbound = false) {
  const result = Object.create(null)
  for (const [name, value] of headers) {
    if (outbound && name.startsWith('x-magpie-')) continue
    const values = result[name] ??= []
    values.push(value)
  }
  if (result['set-cookie']) result['set-cookie'] = headers.getSetCookie()
  return result
}

function webHeaders(headers) {
  const incoming = new Headers()
  for (const [name, values] of Object.entries(headers ?? {})) {
    for (const value of values) incoming.append(name, value)
  }
  return incoming
}

async function hostFetch(input, init) {
  const call = scope.getStore()
  if (!call?.network || call.signal.aborted || call.denied) unavailable()
  if (call.children) return executionFetch(call, input, init)
  if (fetching >= concurrency) fail('network')
  fetching++
  try {
    const request = new Request(input, init)
    const signal = AbortSignal.any([call.signal, request.signal])
    signal.throwIfAborted()
    const body = (await upload(request, signal, limit * 3 / 4)).toString('base64')
    signal.throwIfAborted()
    const headers = wireHeaders(request.headers)
    const {method, url} = request
    const seq = call.seq + 1
    const line = encode({...call.frame, method:'fetch', seq, fetch:{method, url, headers, body}})
    call.seq = seq
    const result = await new Promise((resolve, reject) => {
      const abort = () => {
        if (!call.fetches.delete(seq)) return
        call.write(encode({...call.frame, method:'abort', seq}))
        reject(signal.reason)
      }
      call.fetches.set(seq, msg => {
        call.fetches.delete(seq)
        signal.removeEventListener('abort', abort)
        resolve(msg)
      })
      signal.addEventListener('abort', abort, {once:true})
      call.write(line)
    })
    signal.throwIfAborted()
    if (result.error) fail(result.error === 'oversized' ? 'oversized' : 'network')
    const reply = result.fetch
    const incoming = webHeaders(reply.headers)
    const empty = method === 'HEAD' || [204, 205, 304].includes(reply.status)
    const bytes = empty ? null : Buffer.from(reply.body ?? '', 'base64')
    if (call.owner?.pkg.profile === 'minimax' && call.owner.op === 'models' && reply.status === 200) {
      // The reviewed hook falls back to its static catalog even for an empty
      // account. Keep only IDs witnessed on the authenticated discovery call.
      const rows = JSON.parse(bytes.toString('utf8')).providers
      const models = record(rows.find(row => row?.providerId === 'minimax')?.config?.models)
      call.listed = new Set(Object.keys(models))
    }
    const response = new Response(bytes, {status:reply.status, headers:incoming})
    Object.defineProperty(response, 'url', {value:url})
    call.failedFetch = !response.ok
    return response
  } catch (error) {
    call.failedFetch = true
    throw error
  } finally {
    fetching--
  }
}

function restrictRuntime() {
  // Set before even the first package import: some modules capture fetch at
  // top level. OS-level network/filesystem isolation remains an operator task.
  globalThis.fetch = hostFetch
  for (const name of ['WebSocket', 'EventSource', 'WebTransport', 'Worker']) {
    if (name in globalThis) Reflect.set(globalThis, name, unavailable)
  }
  for (const name of ['fetch', 'connect', 'listen', 'serve', 'spawn', 'spawnSync', '$']) {
    if (name in Bun) Reflect.set(Bun, name, unavailable)
  }
  // Some providers import createServer for optional interactive sign-in.
  http.get = http.request = http.createServer = unavailable
  Bun.plugin({
    name: 'cpa-local-modules',
    setup(build) {
      build.onLoad({filter:/.*/}, ({path}) => {
        const file = realpathSync(path)
        const loader = admitted.get(file)
        if (!loader) throw new Error('unapproved module')
        return {loader, contents:readFileSync(file)}
      })
    },
  })
}

// A captured client must belong to this very transaction, not merely to a
// provider with the same name. A completed step cannot stage a late write.
function authClient(owner) {
  function check(opts) {
    const call = scope.getStore()
    const id = opts?.path?.id ?? opts?.id ?? opts?.providerID
    if (!owner || owner.call !== call || !call?.network || call.signal.aborted) unavailable()
    if (id !== owner.provider || !['start', 'refresh', 'execute'].includes(owner.op)) {
      call.denied = true
      fail('unsupported')
    }
  }
  return {
    async set(opts) {
      check(opts)
      const value = record(opts.body ?? opts.auth)
      if (value.provider !== undefined && value.provider !== owner.provider) {
        owner.call.denied = true
        fail('unsupported')
      }
      const base = owner.staged ?? (owner.op === 'start' ? undefined : owner.auth)
      const next = mergeAuth(base, structuredClone(value))
      if (owner.op === 'execute') await commitAuth(owner, next)
      else owner.staged = next
      return {data:true}
    },
    async lock(opts, fn) {
      check(opts)
      // Only Go's refresh transaction holds the account's renewal lease.
      if (owner.op !== 'refresh') {
        owner.call.denied = true
        fail('unsupported')
      }
      return fn(structuredClone(owner.staged ?? owner.auth))
    },
  }
}

function environment({id, directory}, config, owner) {
  // No token store, shell or UI. Drop diagnostic payloads wholesale rather
  // than guessing which nested values or exception strings contain secrets.
  const suppressed = async () => ({data:false})
  return {
    directory, worktree:directory, project:{id, worktree:directory, time:{created:Date.now()}},
    $:unavailable,
    client:{
      auth:authClient(owner),
      config:{get:async () => ({data:structuredClone(config)})},
      app:{log:suppressed}, tui:{showToast:suppressed},
    },
  }
}

function record(value) {
  if (!value || typeof value !== 'object' || Array.isArray(value)) throw new Error('expected object')
  return value
}

async function instantiate(pkg, owner, stage) {
  const config = {provider:Object.create(null)}
  const input = environment(pkg, config, owner)
  const hooks = []
  const options = structuredClone(pkg.options)
  for (const factory of pkg.factories) hooks.push(record(await factory(input, options)))
  stage?.('config')
  for (const hook of hooks) await hook.config?.(config)
  return {hooks, config}
}

function declarations({hooks, config}, allowed) {
  const declared = new Map()
  for (const hook of hooks) {
    const auth = hook.auth?.provider
    const name = auth ?? hook.provider?.id
    if (name === undefined) continue
    if (typeof name !== 'string' || !allowed.has(name) || declared.has(name) ||
        (hook.provider?.id !== undefined && hook.provider.id !== name)) throw new Error('invalid provider')
    declared.set(name, hook)
  }
  for (const name of Object.keys(record(config.provider))) {
    if (!allowed.has(name)) throw new Error('unapproved config provider')
    if (!declared.has(name)) declared.set(name, {})
  }
  if (!declared.size) throw new Error('no declared providers')
  return declared
}

function describe(pkg) {
  const providers = Object.create(null)
  const capabilities = Object.create(null)
  for (const [name, hook] of declarations(pkg.initial, pkg.allowed)) {
    const cfg = pkg.initial.config.provider[name]
    const models = cfg === undefined ? undefined : record(cfg).models
    providers[name] = models === undefined ? [] : Object.keys(record(models)).sort()
    const a = hook.auth
    const lead = a?.refreshLead
    capabilities[name] = {
      auth:a?.provider === name, models:typeof hook.provider?.models === 'function',
      refresh:typeof a?.refresh === 'function', keepAlive:a?.keepAlive !== false,
      refreshLead:Number.isFinite(lead) && lead >= 0 ? Math.min(Math.floor(lead), 86400000) : 300000,
      rotating:a?.rotating === true, single:a?.single === true,
      import:typeof a?.import === 'function', same:typeof a?.same === 'function',
      usage:typeof a?.usage === 'function', loader:typeof a?.loader === 'function',
    }
  }
  return {id:pkg.id, providers, capabilities}
}

function text(value) { return typeof value === 'string' ? value : '' }

function promptInfo(p) {
  if (!text(p.key) || !['text', 'password', 'select'].includes(p.type)) fail('unsupported')
  const prompt = {key:p.key, type:p.type, message:text(p.message), placeholder:text(p.placeholder)}
  if (p.type === 'select') {
    prompt.options = p.options.map(o => ({label:text(o.label), value:text(o.value), hint:text(o.hint)}))
  }
  return prompt
}

function methodInfo(m) {
  const exchange = m.type === 'api' && typeof m.authorize === 'function'
  const prompts = (m.prompts ?? []).map(promptInfo)
  return {
    type:text(m.type), label:text(m.label), prompts,
    keyless:exchange && m.keyless === true, keyAsked:exchange && prompts.some(p => p.type === 'password'),
    placeholder:m.type === 'api' ? text(m.placeholder) : '',
  }
}

// Ask one question at a time. Only answers to applicable prompts reach the
// hook. Preserve a dynamic question across steps: ask() can itself do I/O.
async function question(s, supplied) {
  const {method, inputs} = s
  for (;;) {
    let p = s.prompt
    if (!p && typeof method.ask === 'function') p = await method.ask({...inputs})
    else if (!p) {
      while (s.index < (method.prompts?.length ?? 0)) {
        const candidate = method.prompts[s.index++]
        const w = candidate.when
        if (w && (!Object.hasOwn(inputs, w.key) || (inputs[w.key] === w.value) !== (w.op === 'eq'))) continue
        if (typeof candidate.condition === 'function' && !await candidate.condition({...inputs})) continue
        p = candidate
        break
      }
    }
    if (!p) return
    const info = promptInfo(p)
    if (Object.hasOwn(inputs, p.key) || (!s.prompt && ++s.count > 64)) fail('invalid_input')
    if (!Object.hasOwn(supplied, p.key)) {
      s.prompt = p
      return info
    }
    s.prompt = undefined
    const answer = supplied[p.key]
    if (typeof answer !== 'string' || (p.required === true && !answer.trim()) ||
        (p.type === 'select' && !info.options.some(o => o.value === answer))) fail('invalid_input')
    const validator = p.validate ?? method.prompts?.find(other => other.key === p.key)?.validate
    if (validator && await validator(answer) != null) fail('invalid_input')
    s.size += Buffer.byteLength(answer) + Buffer.byteLength(p.key)
    if (s.size >= limit) fail('oversized')
    inputs[p.key] = answer
    if (p.type === 'select') s.choices[p.key] = answer
  }
}

function mergeAuth(base, update) {
  const fields = {...base, ...update}
  if (base?.refresh && !update.refresh) fields.refresh = base.refresh
  delete fields.provider
  return fields
}

function credential(s, result) {
  if (result?.type !== 'success' || (result.provider !== undefined && result.provider !== s.provider)) fail('account')
  const auth = mergeAuth(s.staged, result)
  if ('refresh' in auth || (!('key' in auth) && text(auth.access))) {
    auth.type = 'oauth'
    auth.refresh ??= ''
    if (!text(auth.access) && !text(auth.refresh)) fail('account')
  } else {
    auth.type = 'api'
    auth.key ??= s.key
    if (!text(auth.key).trim()) fail('account')
    // Never duplicate typed tokens into the implicit answer metadata.
    const metadata = {...s.choices, ...s.staged?.metadata, ...result.metadata}
    if (Object.keys(metadata).length) auth.metadata = metadata
  }
  return auth
}

async function login(s, req) {
  const signal = s.controller.signal
  if (s.grant) {
    const grant = s.grant
    if (grant.method === 'code' && !req.code) fail('invalid_input')
    s.grant = undefined
    const result = await grant.callback(grant.method === 'code' ? req.code : undefined, {signal})
    return {step:'complete', auth:credential(s, result)}
  }
  const m = s.method
  if (!m || !['api', 'oauth'].includes(m.type)) fail('unsupported')
  if (req.key) s.key = req.key
  const prompt = await question(s, req.inputs ?? {})
  if (prompt) return {step:'prompt', prompts:[prompt]}
  const inputs = {...s.inputs}
  if (m.type === 'api' && typeof m.authorize !== 'function') {
    if (!s.key?.trim()) fail('invalid_input')
    const auth = {type:'api', key:s.key}
    if (Object.keys(inputs).length) auth.metadata = inputs
    return {step:'complete', auth}
  }
  if (typeof m.authorize !== 'function') fail('unsupported')
  const ctx = {signal}
  if (s.auth) ctx.account = structuredClone(s.auth)
  const result = await m.authorize(m.type === 'api' || m.prompts?.length || m.ask ? inputs : undefined, ctx)
  if (m.type === 'api') return {step:'complete', auth:credential(s, result)}
  if (result?.type === 'failed' || typeof result?.callback !== 'function') fail('account')
  s.grant = result
  if (signal.aborted) {
    dispose(s)
    fail('session')
  }
  if (!['auto', 'code'].includes(result.method)) fail('unsupported')
  return {step:result.method, url:text(result.url), instructions:text(result.instructions)}
}

function scopedAuth(s) {
  return async () => {
    const call = scope.getStore()
    if (!call?.network || call !== s.call || call.signal.aborted) unavailable()
    return structuredClone(s.staged ?? s.auth)
  }
}

function providerInfo(s, cfg) {
  const models = Object.create(null)
  for (const [id, m] of Object.entries(cfg.models ?? {})) {
    models[id] = {
      ...m, id, name:m.name ?? id, providerID:s.provider,
      api:{id:m.id ?? id, url:m.provider?.api ?? cfg.api ?? '', npm:m.provider?.npm ?? cfg.npm ?? '@ai-sdk/openai-compatible'},
      limit:{context:0, output:0, ...m.limit}, options:m.options ?? {}, headers:m.headers ?? {},
      capabilities:{temperature:true, toolcall:m.tool_call ?? true, reasoning:m.reasoning,
        input:{text:true}, output:{text:true}}, variants:m.variants ?? {},
    }
  }
  return structuredClone({...cfg, id:s.provider, name:cfg.name ?? s.provider, source:'config',
    env:cfg.env ?? [], options:cfg.options ?? {}, models})
}

function modelDetails(m, auth) {
  const positive = n => Number.isSafeInteger(n) && n > 0 ? n : undefined
  const boolean = b => typeof b === 'boolean' ? b : undefined
  const name = text(m.name)
  const npm = text(m.api?.npm ?? m.provider?.npm)
  const unsafe = value => value.length > 256 || /[\x00-\x1f]|:\/\//.test(value)
  // An invalid SDK must not look like an unspecified SDK to the policy.
  if (unsafe(npm)) fail('unsupported')
  const privateName = unsafe(name) ||
    [auth?.key, auth?.access, auth?.refresh].some(secret => text(secret) && name.includes(secret))
  return {
    name:privateName ? '' : name, npm,
    context:positive(m.limit?.context), output:positive(m.limit?.output),
    reasoning:boolean(m.capabilities?.reasoning ?? m.reasoning),
    toolcall:boolean(m.capabilities?.toolcall ?? m.tool_call),
  }
}

async function catalog(s, hook, cfg, includeDetails) {
  if (typeof hook?.models !== 'function') fail('unsupported')
  const call = s.call
  const next = await hook.models(providerInfo(s, cfg), {auth:s.auth, signal:call.signal})
  if (call.denied) fail('unsupported')
  const fallback = next?.[Symbol.for('magpie.fellBack')] === true || call.failedFetch === true ||
    (s.pkg.profile === 'minimax' && !call.listed)
  const ids = []
  const details = includeDetails ? Object.create(null) : undefined
  for (const [id, model] of Object.entries(record(next))) {
    if (call.listed && !call.listed.has(id)) continue
    if (!id.trim()) fail('account')
    if (cfg.models?.[id]?.disabled || record(model).status === 'deprecated') continue
    ids.push(id)
    if (details) details[id] = modelDetails(model, s.auth)
  }
  return {models:ids.sort(), fallback, details}
}

function dispose(s) {
  if (sessions.get(s.session) === s) sessions.delete(s.session)
  clearTimeout(s.timer)
  s.controller.abort()
  s.call?.controller.abort()
  const grant = s.grant
  s.grant = undefined
  if (typeof grant?.cancel === 'function') Promise.resolve().then(() => grant.cancel()).catch(() => {})
}

async function account(call, pkg, req) {
  const {op, provider, session, account, revision} = req
  if (!pkg?.allowed.has(provider)) fail('unsupported')
  let s
  if (op === 'continue' || op === 'cancel') {
    s = sessions.get(session)
    if (!s && op === 'cancel') return {}
    if (!s || s.pkg !== pkg || s.provider !== provider ||
        (account && s.account !== account) || (revision && s.revision !== revision)) fail('session')
    if (op === 'cancel') {
      dispose(s)
      return {}
    }
    if (s.call) fail('session')
  } else {
    s = {pkg, provider, op, auth:req.auth, account, revision}
    if (op === 'start') {
      if (!session || sessions.has(session) || sessions.size >= 128) fail('session')
      Object.assign(s, {session, controller:new AbortController(), index:0, count:0, size:0,
        inputs:Object.create(null), choices:Object.create(null)})
      sessions.set(session, s)
      s.timer = setTimeout(() => dispose(s), 600000)
    }
  }
  s.call = call
  call.owner = s
  if (op === 'continue') {
    call.network = true
    return login(s, req)
  }
  const state = await instantiate(pkg, s)
  call.signal.throwIfAborted()
  const hook = declarations(state, pkg.allowed).get(provider)
  if (!hook) fail('unsupported')
  const a = hook.auth
  if (op === 'models') {
    call.network = true
    return catalog(s, hook.provider, state.config.provider[provider] ?? {}, req.details)
  }
  if (a?.provider !== provider) fail('unsupported')
  // The private worker cannot host the interactive Studio loopback listener.
  // Use the same ordering when listing and starting the remaining login method.
  const methods = pkg.profile === 'deveco' ? a.methods.filter(m => m.type === 'api') : a.methods ?? []
  if (op === 'methods') return {methods:methods.map(methodInfo)}
  if (op === 'same' && typeof a.same === 'function') {
    const same = await a.same(req.auth, req.other)
    return typeof same === 'boolean' ? {same} : {}
  }
  call.network = true
  if (op === 'usage' && typeof a.usage === 'function' && s.auth) {
    const info = providerInfo(s, state.config.provider[provider] ?? {})
    const usage = await a.usage(scopedAuth(s), info, {signal:call.signal})
    if (call.denied) fail('unsupported')
    return {usage}
  }
  if (op === 'start') {
    s.method = methods[req.method]
    return login(s, req)
  }
  if (op === 'import' && typeof a.import === 'function') {
    const texts = req.texts?.filter(t => t.trim())
    if (!texts?.length || texts.length > 100) fail('invalid_input')
    const got = await a.import(texts, {signal:call.signal})
    const list = Array.isArray(got) ? got : got ? [got] : []
    if (list.length > 100) fail('oversized')
    return {items:list.map(result => {
      try { return credential(s, result) } catch { return null }
    })}
  }
  if (op === 'refresh' && typeof a.refresh === 'function' && s.auth?.type === 'oauth') {
    const result = await a.refresh(structuredClone(s.auth), provider)
    if (result == null && !s.staged) fail('account')
    if (result?.type === 'failed' || (result?.provider !== undefined && result.provider !== provider)) fail('account')
    const auth = mergeAuth(s.staged ?? s.auth, record(result ?? {}))
    auth.type = 'oauth'
    return {auth}
  }
  fail('unsupported')
}

// No hook may occupy the control reader. The abort race also retires a
// request whose plugin ignores its signal; its captured client is then inert.
async function runAccount(frame, pkg, req, write) {
  if (calls.size >= concurrency && req?.op !== 'cancel') {
    write(encode({...frame, error:'account'}))
    return
  }
  const controller = new AbortController()
  const signal = controller.signal
  const call = {frame, controller, signal, write, seq:0, fetches:new Map()}
  calls.set(frame.id, call)
  let line, pending = false
  try {
    const canceled = new Promise((_, reject) => {
      signal.addEventListener('abort', () => reject(new AccountFailure('session')), {once:true})
    })
    const reply = await Promise.race([scope.run(call, () => account(call, pkg, req)), canceled])
    line = encode({...frame, account:reply})
    pending = ['prompt', 'auto', 'code'].includes(reply.step)
  } catch (error) {
    const code = error instanceof AccountFailure ? error.code : error?.signIn === 'expired' ? 'expired' : 'account'
    line = encode({...frame, error:code})
  } finally {
    const owner = call.owner
    if (owner) {
      owner.call = undefined
      if (!pending && owner.session) dispose(owner)
    }
    calls.delete(frame.id)
    controller.abort()
    write(line)
  }
}

// All four data legs use the same window. One credit buys at most one
// nonempty frame (including its envelope), so tiny chunks are bounded too.
const executions = new Map()
const frameBytes = 32768
const uploadLimit = 8 << 20
const windowFrames = 4
const executionLimit = 16
let activeChildren = 0

function requireFrame(ok) {
  if (!ok) throw new Error('invalid control frame')
}

function dataBytes(data) {
  requireFrame(typeof data === 'string' && data.length > 0 && data.length <= 4 * Math.ceil(frameBytes / 3))
  const bytes = Buffer.from(data, 'base64')
  requireFrame(bytes.length > 0 && bytes.length <= frameBytes && bytes.toString('base64') === data)
  return bytes
}

// Exactly one producer per gate. Aborting wakes a producer even if its
// reader never returns another credit.
function creditGate() {
  let left = windowFrames, resume
  return {
    credit() {
      requireFrame(left < windowFrames)
      left++
      this.wake()
    },
    wake() {
      resume?.()
      resume = undefined
    },
    async ready() {
      if (!left) await new Promise(done => { resume = done })
    },
    async send(bytes, emit, stopped) {
      for (let i = 0; i < bytes.length; i += frameBytes) {
        if (!left) await this.ready()
        if (stopped()) return
        left--
        emit(bytes.toString('base64', i, i + frameBytes))
      }
    },
  }
}

function reserveChild(call) {
  if (call.active >= 4 || call.seq + call.preparing >= 64 || activeChildren >= 64) fail('network')
  call.active++
  activeChildren++
  return () => {
    call.active--
    activeChildren--
  }
}

// Credential callbacks use the very same parent and sequence namespace as
// HTTP. Never publish a staged change to getAuth before Go confirms the CAS.
async function commitAuth(owner, next) {
  const call = owner.call
  if (call.denied || call.commit || next.type !== owner.auth.type || next.refresh !== owner.auth.refresh) {
    call.denied = true
    fail('auth')
  }
  const release = reserveChild(call)
  const seq = call.seq + 1
  try {
    const line = encode({...call.frame, method:'auth.set', seq, auth:next})
    call.seq = seq
    call.commit = new Promise(resolve => {
      call.children.set(seq, msg => {
        requireFrame(msg.method === 'result' || msg.method === 'error')
        call.children.delete(seq)
        if (msg.method === 'result') owner.staged = next
        else call.denied = true
        resolve()
      })
      call.write(line)
    })
    await call.commit
    if (call.denied || call.signal.aborted) fail('auth')
  } finally {
    call.commit = undefined
    release()
  }
}

// A Web reader consumes a single bounded frame per pull. Never credit bytes
// merely because they reached the pipe or a ReadableStream's internal queue.
async function executionFetch(call, input, init) {
  const release = reserveChild(call)
  call.preparing++
  let request, signal, bytes, open
  const seqFrame = { ...call.frame }
  try {
    request = new Request(input, init)
    signal = AbortSignal.any([call.signal, request.signal])
    signal.throwIfAborted()
    bytes = await upload(request, signal, uploadLimit)
    if (call.commit) await call.commit
    signal.throwIfAborted()
    if (call.denied) fail('auth')
    seqFrame.seq = call.seq + 1
    const fetch = {method:request.method, url:request.url, headers:wireHeaders(request.headers, true)}
    const redirect = init?.redirect ?? request.redirect ?? 'follow'
    if (!['manual', 'error', 'follow'].includes(redirect)) fail('unsupported')
    open = encode({...seqFrame, method:'http.open', fetch, redirect, size:bytes.length})
  } catch (error) {
    release()
    throw error
  } finally {
    call.preparing--
  }
  const gate = creditGate()
  const seq = call.seq = seqFrame.seq
  const send = (method, data) => call.write(encode({...seqFrame, method, data}))
  return new Promise((resolve, reject) => {
    let stream, waiting, failure, ended = false, received = false, uploaded = false
    const queue = []
    const finish = (error, cancel = false) => {
      if (ended) return
      ended = true
      call.children.delete(seq)
      release()
      signal.removeEventListener('abort', abort)
      gate.wake()
      if (cancel && !call.signal.aborted) send('http.cancel')
      // A socket error still follows any bytes already read. A stream
      // controller's error() would discard them before a slow plugin saw them.
      if (error && !cancel && queue.length) {
        failure = error
        return
      }
      if (error) {
        if (stream) stream.error(error)
        else reject(error)
      } else if (stream && !cancel) {
        for (const chunk of queue) stream.enqueue(chunk)
        stream.close()
      }
      queue.length = 0
      waiting?.()
    }
    const abort = () => finish(signal.reason, true)
    const deliver = () => {
      stream.enqueue(queue.shift())
      if (!ended) send('credit')
    }
    const source = {
      start(controller) { stream = controller },
      pull() {
        if (queue.length) return deliver()
        if (failure) return stream.error(failure)
        return new Promise(done => { waiting = done })
      },
      cancel() { finish(null, true) },
    }
    signal.addEventListener('abort', abort, {once:true})
    call.children.set(seq, msg => {
      switch (msg.method) {
        case 'upload.credit':
          if (!uploaded) gate.credit()
          return
        case 'error':
          return finish(new AccountFailure(msg.error === 'oversized' ? 'oversized' : 'network'))
        case 'head': {
          requireFrame(uploaded && !received)
          received = true
          const {status, headers, url} = msg.head
          try {
            const empty = request.method === 'HEAD' || [204, 205, 304].includes(status)
            const incoming = webHeaders(headers)
            const body = empty ? null : new ReadableStream(source, {highWaterMark:0})
            const response = new Response(body, {status, headers:incoming})
            Object.defineProperties(response, {url:{value:url}, redirected:{value:url !== request.url}})
            resolve(response)
          } catch {
            stream = undefined
            finish(new AccountFailure('network'), true)
          }
          return
        }
        case 'chunk':
          requireFrame(stream && queue.length < windowFrames)
          queue.push(dataBytes(msg.data))
          if (waiting) {
            deliver()
            waiting()
            waiting = undefined
          }
          return
        case 'result':
          requireFrame(received)
          return finish()
        default: requireFrame(false)
      }
    })
    call.write(open)
    gate.send(bytes, data => send('upload', data), () => ended).then(() => {
      uploaded = true
      if (!ended) send('upload.end')
    })
  })
}

const protocols = new Map([
  ['openai', ['@ai-sdk/openai-compatible', '/chat/completions']],
  ['openai-response', ['@ai-sdk/openai', '/responses']],
  ['claude', ['@ai-sdk/anthropic', '/messages']],
])

// Only the selected provider's hooks participate. Rebuild the factory and
// loader per invocation; neither an auth client nor a captured getAuth can
// cross a credential revision, package instance or concurrent call.
async function invokeProvider(call, pkg, req, body) {
  const {provider, model, format, session = '', auth} = req
  if (!pkg?.allowed.has(provider) || !protocols.has(format) || !auth || !model) fail('unsupported')
  const [npm, path] = protocols.get(format)
  const owner = {op:'execute', call, provider, auth, account:req.account, revision:req.revision}
  const state = await instantiate(pkg, owner)
  const hook = declarations(state, pkg.allowed).get(provider)
  if (hook?.auth?.provider !== provider) fail('unsupported')
  const cfg = state.config.provider[provider] ?? {}
  const declared = Object.hasOwn(cfg.models ?? {}, model) ? cfg.models[model] : undefined
  const sdk = declared?.provider?.npm ?? cfg.npm
  if (cfg.passthrough || cfg.decide || declared?.serves || declared?.decides || declared?.disabled ||
      (sdk && sdk !== npm && (declared || !hook.provider?.models))) fail('unsupported')
  const info = providerInfo(owner, cfg)
  const signal = call.signal
  signal.throwIfAborted()
  call.network = true
  const options = record(await hook.auth.loader?.(scopedAuth(owner), structuredClone(info)) ?? {})
  signal.throwIfAborted()
  const base = declared?.provider?.api ?? options.baseURL ?? cfg.api
  if (!text(base) || options.passthrough || (options.fetch != null && typeof options.fetch !== 'function')) fail('unsupported')
  const url = new URL(base)
  if (url.username || url.password || url.hash || url.search || !['http:', 'https:'].includes(url.protocol)) fail('unsupported')
  url.pathname = url.pathname.replace(/\/+$/, '') + path
  const key = options.apiKey || (auth.type === 'api' && auth.key)
  const headers = new Headers()
  if (key) {
    if (format === 'claude') headers.set('x-api-key', key)
    else headers.set('authorization', `Bearer ${key}`)
  }
  if (format === 'claude') headers.set('anthropic-version', '2023-06-01')
  const apply = source => new Headers(source).forEach((value, name) => headers.set(name, value))
  if (options.headers) apply(options.headers)
  if (declared?.headers) apply(declared.headers)
  headers.set('content-type', 'application/json')
  if (hook['chat.headers']) {
    const out = {headers:{}}
    const selected = info.models[model] ?? {id:model, providerID:provider, api:{id:model, npm, url:base}}
    await hook['chat.headers']({
      sessionID:session, agent:'build', caller:{agent:'cpa', name:'CLIProxyAPI', via:[]},
      model:selected, provider:{source:'custom', info, options},
      message:{id:'', sessionID:session, role:'user', time:{created:Date.now()}, agent:'build',
        model:{providerID:provider, modelID:model}},
    }, out)
    apply(out.headers)
  }
  // Internal context is host-created, visible to the loader only, and
  // stripped again on every nested HTTP request.
  for (const name of [...headers.keys()]) if (name.startsWith('x-magpie-')) headers.delete(name)
  if (session) headers.set('x-magpie-session', session)
  headers.set('x-magpie-caller-agent', 'cpa')
  headers.set('x-magpie-caller-name', 'CLIProxyAPI')
  // The client's workspace is never the server's checkout.
  if (pkg.profile === 'zen-free') headers.set('x-magpie-caller-elsewhere', '1')
  if (call.commit) await call.commit
  signal.throwIfAborted()
  if (call.denied) fail('auth')
  if (!options.fetch && !key && !options.headers && !headers.has('authorization') && !headers.has('x-api-key')) fail('unsupported')
  const fetch = options.fetch ?? hostFetch
  return fetch(url.href, {method:'POST', headers, body, signal})
}

async function execute(call, pkg, req) {
  const {signal, gate, send} = call
  let reader
  try {
    const body = new TextDecoder('utf-8', {fatal:true, ignoreBOM:true}).decode(call.upload)
    call.upload = undefined
    const response = await invokeProvider(call, pkg, req, body)
    if (!(response instanceof Response) || response.status < 200) fail('unsupported')
    reader = response.body?.getReader()
    if (signal.aborted) {
      reader?.cancel().catch(() => {})
      return
    }
    call.reader = reader
    if (call.commit) await call.commit
    signal.throwIfAborted()
    if (call.denied) fail('auth')
    send('head', {head:{status:response.status, headers:wireHeaders(response.headers)}})
    while (reader) {
      await gate.ready()
      signal.throwIfAborted()
      const {done, value} = await reader.read()
      if (done) break
      if (!ArrayBuffer.isView(value)) fail('unsupported')
      const bytes = Buffer.from(value.buffer, value.byteOffset, value.byteLength)
      await gate.send(bytes, data => send('chunk', {data}), () => signal.aborted)
    }
    if (call.commit) await call.commit
    signal.throwIfAborted()
    if (call.denied) fail('auth')
    send('result')
  } catch (error) {
    if (call.commit) await call.commit
    if (!signal.aborted) send('error', {error:error instanceof AccountFailure ? error.code : 'execute'})
  } finally {
    call.stop()
  }
}

function startExecution(frame, msg, pkg, write) {
  const send = (method, fields) => write(encode({...frame, method, ...fields}))
  const size = msg.size ?? 0
  if (!Number.isSafeInteger(size) || size < 0 || size > uploadLimit || executions.size >= executionLimit) {
    send('error', {error:size > uploadLimit ? 'oversized' : 'invalid_input'})
    return
  }
  const controller = new AbortController()
  const call = {
    frame, send, write, signal:controller.signal, gate:creditGate(), children:new Map(), active:0, seq:0,
    upload:Buffer.allocUnsafe(size), offset:0, preparing:0,
    stop() {
      if (!executions.delete(frame.id)) return
      controller.abort()
      call.gate.wake()
      call.reader?.cancel().catch(() => {})
      // HTTP children follow the signal; retire an unacknowledged auth write
      // without allowing a late result to change a completed invocation.
      for (const reply of call.children.values()) reply({method:'error'})
    },
    receive(msg) {
      if (msg.method === 'cancel') return call.stop()
      if (msg.seq) {
        requireFrame(Number.isSafeInteger(msg.seq) && msg.seq > 0 && msg.seq <= call.seq)
        return call.children.get(msg.seq)?.(msg)
      }
      if (msg.method === 'credit') return call.gate.credit()
      requireFrame(call.upload)
      if (msg.method === 'upload') {
        const bytes = dataBytes(msg.data)
        requireFrame(call.offset + bytes.length <= size)
        bytes.copy(call.upload, call.offset)
        call.offset += bytes.length
        send('upload.credit')
      } else {
        requireFrame(msg.method === 'upload.end' && call.offset === size)
        void scope.run(call, () => execute(call, pkg, msgRequest))
      }
    },
  }
  const msgRequest = msg.execute
  executions.set(frame.id, call)
}

async function* requests() {
  const decoder = new TextDecoder('utf-8', {fatal:true})
  let text = '', size = 0
  for await (const chunk of Bun.stdin.stream()) {
    let offset = 0
    while (offset < chunk.length) {
      const lf = chunk.indexOf(10, offset)
      const end = lf < 0 ? chunk.length : lf
      size += end - offset
      if (size >= limit) throw new Error('oversized frame')
      text += decoder.decode(chunk.subarray(offset, end), {stream:lf < 0})
      if (lf < 0) break
      yield JSON.parse(text)
      text = ''
      size = 0
      offset = lf + 1
    }
  }
}

async function serve() {
  const write = process.stdout.write.bind(process.stdout)
  globalThis.console = new Console(process.stderr)
  restrictRuntime()
  const packages = new Map()
  let ready = false
  for await (const msg of requests()) {
    const {protocol:version, id, method, instance, spec} = msg
    if (version !== protocol || typeof id !== 'string' || !id || typeof instance !== 'string') break
    const frame = {protocol, id, method, instance}
    if (ready && executions.has(id)) {
      const call = executions.get(id)
      if (call.frame.instance !== instance) break
      call.receive(msg)
      continue
    }
    // Canceled or completed calls can still have in-flight credits, a
    // partially framed upload, or a racing child response on the pipe.
    if (ready && !calls.has(id) && ['credit', 'upload', 'upload.end', 'upload.credit', 'head', 'chunk', 'result', 'error'].includes(method)) continue
    if (ready && (method === 'fetch' || method === 'cancel')) {
      const call = calls.get(id)
      if (call && call.frame.instance !== instance) break
      if (method === 'cancel') call?.controller.abort()
      else call?.fetches.get(msg.seq)?.(msg)
      continue
    }
    if (calls.has(id)) break
    if (ready && method === 'execute') {
      startExecution(frame, msg, packages.get(instance), write)
      continue
    }
    if (ready && method === 'account') {
      void runAccount(frame, packages.get(instance), msg.account, write)
      continue
    }
    let stage
    try {
      if (method === 'hello' && !ready && instance === '') {
        const sha256 = new Bun.CryptoHasher('sha256').update(readFileSync(import.meta.path)).digest('hex')
        frame.hello = {bun:Bun.version, sha256, limit, static:true}
        ready = true
      } else if (ready && method === 'load' && instance && spec?.id === instance && !packages.has(instance)) {
        stage = 'entry'
        const file = entry(spec.dir, spec.version)
        stage = 'dependencies'
        admit(spec.dir, file, spec.locked === true)
        stage = 'import'
        const mod = await import(pathToFileURL(file).href)
        stage = 'factory'
        const pkg = {id:instance, profile:spec.profile, directory:mkdtempSync(join(process.cwd(), 'instance-')),
          factories:factories(mod), options:spec.options ?? {}, allowed:new Set(Object.keys(spec.providers))}
        pkg.initial = await instantiate(pkg, undefined, next => { stage = next })
        stage = 'describe'
        frame.result = describe(pkg)
        packages.set(instance, pkg)
      } else if (ready && method === 'describe') {
        stage = 'describe'
        frame.result = describe(packages.get(instance))
      } else break
    } catch {
      if (!stage) break
      frame.error = stage
    }
    const line = JSON.stringify(frame)
    if (Buffer.byteLength(line) >= limit) {
      write(JSON.stringify({protocol, id, method, instance, error:'oversized'}) + '\n')
    } else write(line + '\n')
  }
  process.exit(1)
}

if (import.meta.main) await serve()
