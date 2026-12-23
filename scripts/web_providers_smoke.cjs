// Run with Node.js, local Chrome, Playwright and a built broker.
const assert=require('node:assert/strict')
const fs=require('node:fs')
const path=require('node:path')
const {spawn,execFileSync}=require('node:child_process')
const {once}=require('node:events')
const {chromium}=require('playwright')
const sleep=ms=>new Promise(resolve=>setTimeout(resolve,ms))
const root=path.resolve(__dirname,'..')
const binary=path.join(root,'broker')
const dir=fs.mkdtempSync('/tmp/rb-web-')
const flags=['--state-dir',dir]
function cli(action,key,...args) {
  return JSON.parse(execFileSync(binary,[action,...(key?[key]:[]),...flags,...args],{timeout:50000}))
}
const acquire=()=>cli('acquire',null,'--need','{"type":"preview"}','--need','{"type":"browser"}')
async function wait(id,state) {
  for(let i=0;i<60;i++) {
    const r=cli('status',id,'--json')
    if(r.state===state) return
    if(['failed','quarantined','cancelled'].includes(r.state)) throw Error(r.state+' '+r.reason)
    await sleep(200)
  }
  throw Error('timeout '+state)
}
async function checkout(id) {
  const grant=cli('confirm',id)
  assert.equal(grant.state,'granted')
  const ticket=path.join(dir,id)
  fs.writeFileSync(ticket,JSON.stringify(grant),{mode:0o600})
  const {browser,preview}=Object.fromEntries(grant.targets.map(t=>[t.type,t.connection]))
  const client=await chromium.connect(browser.wsEndpoint,{timeout:5000})
  assert.equal(client.contexts().length,0)
  return {...preview,client,ticket}
}
async function main(){
  fs.writeFileSync(path.join(dir,'broker.toml'),`[pools.compute]
capacity=1
[workloads.build]
pool="compute"
[leases]
ttl="6s"
offer="20s"
prepare="45s"
`+['preview','chrome'].map(name=>`[providers.${name}]
command="node"
args=[${JSON.stringify(path.join(root,'providers',name+'.cjs'))}]
`).join(''))
  const broker=spawn(binary,['serve',...flags],{stdio:'inherit'})
  try {
    for(let i=0;i<200 && !fs.existsSync(path.join(dir,'broker.sock'));i++) await sleep(25)
    const a=acquire(), b=acquire()
    assert.equal(a.state,'offered')
    assert.equal(b.state,'queued')
    const first=await checkout(a['acquire-id'])
    assert.equal((await fetch(first.url)).status,404)
    fs.writeFileSync(path.join(first.directory,'index.html'),'<button onclick="this.textContent=42">Compute</button>')
    fs.symlinkSync(path.join(dir,'broker.toml'),path.join(first.directory,'link'))
    for(const suffix of ['link','.env','%2e%2e%2fbroker.toml']){
      assert.equal((await fetch(first.url+suffix)).status,404)
    }
    const page=await first.client.newPage()
    page.setDefaultTimeout(3000)
    await page.goto(first.url)
    await page.getByText('Compute').click()
    assert.equal(await page.locator('button').innerText(),'42')
    await page.evaluate(()=>localStorage.setItem('test','old'))
    assert.equal(cli('status',b['acquire-id'],'--json').state,'queued')
    cli('release',null,'--lease-file',first.ticket)
    await wait(a['acquire-id'],'released')
    assert(!first.client.isConnected() && !fs.existsSync(first.directory))
    await assert.rejects(fetch(first.url))
    await wait(b['acquire-id'],'offered')
    const second=await checkout(b['acquire-id'])
    assert.notEqual(second.directory,first.directory)
    assert.equal((await fetch(second.url)).status,404)
    console.log('OK Chrome click, HTTP isolation, queue, release and fresh checkout')
    await wait(b['acquire-id'],'released')
    assert(!second.client.isConnected() && !fs.existsSync(second.directory))
    await assert.rejects(fetch(second.url))
    console.log('OK TTL, disconnected browsers and closed preview URLs')
  } finally {
    if (broker.exitCode===null && broker.signalCode===null) {
      const exited=once(broker,'exit')
      broker.kill()
      await exited
    }
    fs.rmSync(dir,{recursive:true,force:true})
  }
}
main().catch(e=>{console.error(e.message);process.exitCode=1})
