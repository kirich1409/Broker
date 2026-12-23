// One disposable Playwright browser, accessible only over loopback.
const {chromium} = require('playwright')
const slot = require('./local-slot.cjs')

slot('browser',async () => {
  const server = await chromium.launchServer({
    channel:'chrome', headless:true, host:'127.0.0.1', port:0,
    chromiumSandbox:true, timeout:30000,
    env:Object.fromEntries(['HOME','TMPDIR','PATH','LANG'].filter(k=>process.env[k]).map(k=>[k,process.env[k]]))
  })
  let alive = true
  server.once('close',()=>{alive=false})
  return {
    connection:{wsEndpoint:server.wsEndpoint()},
    alive:()=>alive,
    async close() {
      if (alive) await server.close()
    }
  }
}).catch(()=>process.exitCode=1)
