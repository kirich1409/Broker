// One cold resource per configured provider. No queue, timer or lease policy here.
const fs = require('node:fs')
const path = require('node:path')
const readline = require('node:readline')
const {randomUUID} = require('node:crypto')

module.exports = async function slot(type, start) {
  const dir = fs.realpathSync(process.env.BROKER_PROVIDER_DIR)
  const marker = path.join(dir, 'active.json')
  const base = {id: type, type, tags: []}
  let active

  function owner() {
    try { return JSON.parse(fs.readFileSync(marker, 'utf8')) }
    catch (e) { if (e.code !== 'ENOENT') throw e }
  }

  function resource() {
    if (active && active.service.alive()) {
      return {...base, state:'busy', instance:active.instance, generation:active.generation,
              connection:active.service.connection}
    }
    return {...base, instance:'slot-'+type, state:owner() ? 'unavailable' : 'cold'}
  }

  async function close() {
    if (!active) return
    await active.service.close()
    if (active.service.alive() || owner()?.generation !== active.generation) throw Error()
    fs.unlinkSync(marker)
    active = undefined
  }

  async function handle(method, p) {
    if (method === 'initialize') {
      return {protocol:1, types:[type], operations:['list','prepare','release']}
    }
    if (method === 'list') return {resources:[resource()]}
    const {id, generation, instance} = p
    if (id !== type || !/^gen_[0-9a-f]{32}$/.test(generation)) throw Error()
    const previous = owner()
    if (method === 'release') {
      // A stale release must never close a newer instance. After a hard crash
      // retain the marker until the operator verifies cleanup.
      if (previous) {
        if (previous.generation !== generation || active?.generation !== generation ||
            ![active.instance, 'slot-'+type].includes(instance)) throw Error()
        await close()
      }
      return {generation, clean:true}
    }
    if (method !== 'prepare') throw Error()
    if (previous) {
      if (active?.generation !== generation || previous.generation !== generation ||
          !active.service.alive() || ![active.instance,'slot-'+type].includes(instance)) throw Error()
      return resource()
    }
    if (instance !== 'slot-'+type || active) throw Error()
    const record = {generation, instance:randomUUID(), pid:process.pid}
    fs.writeFileSync(marker, JSON.stringify(record), {flag:'wx',mode:0o600,flush:true})
    // Keep the marker on an ambiguous start. Never advertise a second slot.
    active = {...record, service:await start(path.join(dir,generation))}
    return resource()
  }

  const lines = readline.createInterface({input:process.stdin})
  process.once('SIGTERM', () => lines.close())
  try {
    for await (const line of lines) {
      let request
      const response = {jsonrpc:'2.0'}
      try {
        request = JSON.parse(line)
        response.id = request.id
        response.result = await handle(request.method,request.params)
      } catch {
        response.error = {code:-32000,message:'operation refused'}
      }
      process.stdout.write(JSON.stringify(response)+'\n')
    }
  } finally {
    await close()
  }
}
