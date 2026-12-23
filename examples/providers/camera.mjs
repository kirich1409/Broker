// An independent Node.js example with one virtual, generation-scoped camera.
import { readFileSync, writeFileSync, renameSync, existsSync } from 'node:fs'
import { join } from 'node:path'
import { createInterface } from 'node:readline'
import { randomUUID } from 'node:crypto'

const file = join(process.env.BROKER_PROVIDER_DIR, 'camera.json')
const resource = existsSync(file) ? JSON.parse(readFileSync(file, 'utf8')) :
  { type: 'camera', id: 'preview', instance: randomUUID(), state: 'free', tags: ['demo'] }
function save() {
  writeFileSync(file + '.tmp', JSON.stringify(resource), {mode: 0o600})
  renameSync(file + '.tmp', file)
}
save()
function handle(method, p) {
  if (method === 'initialize') {
    return {protocol: 1, types: ['camera'], operations: ['list', 'prepare', 'release']}
  }
  if (method === 'list') return {resources: [resource]}
  if (p.instance !== resource.instance || p.id !== resource.id ||
      (resource.generation && resource.generation !== p.generation)) throw Error()
  if (method === 'prepare') {
    Object.assign(resource, {state: 'busy', generation: p.generation,
      connection: {stream: 'demo://' + p.generation}})
    save()
    return resource
  }
  if (method === 'release') {
    resource.state = 'free'
    delete resource.connection
    delete resource.generation
    save()
    return {clean: true, generation: p.generation}
  }
  throw Error()
}
for await (const line of createInterface({input: process.stdin})) {
  const {id, method, params} = JSON.parse(line)
  const reply = {jsonrpc: '2.0', id}
  try { reply.result = handle(method, params) }
  catch { reply.error = {code: -32000, message: 'operation refused'} }
  process.stdout.write(JSON.stringify(reply) + '\n')
}
