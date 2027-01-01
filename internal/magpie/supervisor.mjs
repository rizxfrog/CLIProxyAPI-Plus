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
function admit(directory, file) {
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
      if (!spec.startsWith('./') && !spec.startsWith('../')) throw new Error('external module')
      inside(root, resolve(dirname(path), spec))
      pending.push(realpathSync(Bun.resolveSync(spec, dirname(path))))
    }
  }
}

function unavailable() { throw new Error('unavailable during provider discovery') }

function restrictRuntime() {
  // Set before even the first package import: some modules capture fetch at
  // top level. OS-level network/filesystem isolation remains an operator task.
  globalThis.fetch = async () => unavailable()
  globalThis.WebSocket = unavailable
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

function environment(id, config) {
  const directory = mkdtempSync(join(process.cwd(), 'instance-'))
  // No token store, shell or UI. Drop diagnostic payloads wholesale rather
  // than guessing which nested values or exception strings contain secrets.
  const suppressed = async () => ({data:false})
  return {
    directory, worktree:directory, project:{id, worktree:directory, time:{created:Date.now()}},
    $:unavailable,
    client:{
      auth:{set:async () => unavailable()},
      config:{get:async () => ({data:structuredClone(config)})},
      app:{log:suppressed}, tui:{showToast:suppressed},
    },
  }
}

function record(value) {
  if (!value || typeof value !== 'object' || Array.isArray(value)) throw new Error('expected object')
  return value
}

function describe({id, hooks, config, allowed}) {
  const providers = Object.create(null)
  for (const hook of hooks) {
    const auth = hook.auth?.provider
    const name = auth ?? hook.provider?.id
    if (name === undefined) continue
    if (typeof name !== 'string' || !allowed.has(name) || Object.hasOwn(providers, name) ||
        (hook.provider?.id !== undefined && hook.provider.id !== name)) throw new Error('invalid provider')
    providers[name] = []
  }
  for (const [name, value] of Object.entries(record(config.provider))) {
    if (!allowed.has(name)) throw new Error('unapproved config provider')
    const models = record(value).models
    providers[name] = models === undefined ? [] : Object.keys(record(models)).sort()
  }
  if (!Object.keys(providers).length) throw new Error('no declared providers')
  return {id, providers}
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
  for await (const {protocol:version, id, method, instance, spec} of requests()) {
    if (version !== protocol || typeof id !== 'string' || !id || typeof instance !== 'string') break
    const frame = {protocol, id, method, instance}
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
        admit(spec.dir, file)
        stage = 'import'
        const mod = await import(pathToFileURL(file).href)
        stage = 'factory'
        const config = {provider:Object.create(null)}
        const input = environment(instance, config)
        const hooks = []
        for (const factory of factories(mod)) hooks.push(record(await factory(input, spec.options ?? {})))
        stage = 'config'
        for (const hook of hooks) await hook.config?.(config)
        const pkg = {id:instance, hooks, config, allowed:new Set(Object.keys(spec.providers))}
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
