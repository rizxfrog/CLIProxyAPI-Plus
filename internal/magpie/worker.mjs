// P0 transport. Run only trusted local fixtures; the fetch shim is not a sandbox.
import { AsyncLocalStorage } from 'node:async_hooks'
import { createInterface } from 'node:readline'

const scope = new AsyncLocalStorage()
const calls = new Map()
const requests = new Map()
let seq = 0
const send = frame => process.stdout.write(JSON.stringify(frame) + '\n')
console.log = console.info = console.debug = console.warn = console.error = () => {}

// A pull grants exactly one bounded data frame. Never buffer a response in the mux.
globalThis.fetch = async (url, init) => {
  const owner = scope.getStore()
  if (!owner || owner.signal.aborted) throw new Error('missing active request')
  const req = new Request(url, init)
  const body = req.body ? Buffer.from(await req.arrayBuffer()).toString('base64') : ''
  const sub = ++seq
  const signal = AbortSignal.any([owner.signal, req.signal])
  signal.throwIfAborted()
  return new Promise((resolve, reject) => {
    let stream, pulled
    const finish = error => {
      if (!requests.delete(sub)) return
      signal.removeEventListener('abort', abort)
      if (error) {
        if (stream) stream.error(error)
        else reject(error)
      } else stream?.close()
      pulled?.()
    }
    const cancel = () => {
      send({op:'cancel', id:owner.id, sub})
      stream = null
      finish()
    }
    const abort = () => {
      send({op:'cancel', id:owner.id, sub})
      finish(signal.reason)
    }
    signal.addEventListener('abort', abort, {once:true})
    requests.set(sub, msg => {
      if (msg.op === 'error') return finish(new Error('host HTTP failed'))
      if (msg.op === 'end') return finish()
      if (msg.op === 'data') {
        stream.enqueue(Buffer.from(msg.body, 'base64'))
        pulled()
        return
      }
      const empty = req.method === 'HEAD' || [204,205,304].includes(msg.status)
      const source = empty ? null : new ReadableStream({
        start(controller) { stream = controller },
        pull() { return new Promise(done => {
          pulled = done
          send({op:'credit', id:owner.id, sub})
        }) }, cancel
      }, {highWaterMark:0})
      const response = new Response(source, {status:msg.status, headers:msg.headers})
      Object.defineProperty(response, 'url', {value:req.url})
      resolve(response)
      if (empty) cancel()
    })
    send({op:'http', id:owner.id, sub, url:req.url, method:req.method, headers:[...req.headers], body})
  })
}

const {run} = await import('./provider.mjs')
async function execute({id,input}, controller) {
  const signal = controller.signal
  try {
    const response = await run(input, signal)
    send({op:'head', id, status:response.status, headers:[...response.headers]})
    const reader = response.body?.getReader()
    let chunk
    while (reader) {
      if (!controller.ready) await new Promise(resolve => { controller.resume = resolve })
      controller.ready = false
      controller.resume = null
      signal.throwIfAborted()
      if (!chunk?.length) {
        let result
        do { result = await reader.read() } while (!result.done && !result.value.length)
        if (result.done) break
        chunk = result.value
      }
      const data = chunk.subarray(0, 16384)
      chunk = chunk.subarray(data.length)
      send({op:'data', id, body:Buffer.from(data).toString('base64')})
    }
    send({op:'end', id})
  } catch {
    if (!signal.aborted) send({op:'error', id})
  } finally {
    calls.delete(id)
    controller.abort()
  }
}

for await (const line of createInterface({input:process.stdin, crlfDelay:Infinity})) {
  const msg = JSON.parse(line)
  if (msg.sub) requests.get(msg.sub)?.(msg)
  else if (msg.op === 'execute') {
    const controller = new AbortController()
    calls.set(msg.id, controller)
    scope.run({id:msg.id, signal:controller.signal}, () => execute(msg, controller))
  } else {
    const controller = calls.get(msg.id)
    if (!controller) continue
    if (msg.op === 'abort') controller.abort()
    else if (msg.op === 'credit') controller.ready = true
    else throw new Error('invalid control frame')
    controller.resume?.()
  }
}
