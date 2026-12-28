/* Optional acceptance test. Needs Playwright and local Google Chrome. */
const { chromium } = require('playwright')
const { spawn, execFileSync } = require('node:child_process')
const fs = require('node:fs')
const path = require('node:path')
const { once } = require('node:events')
const assert = require('node:assert/strict')
const root = path.resolve(__dirname, '..')
const bin = path.resolve(process.argv[2] || path.join(root,'broker'))
const shots = process.argv[3]
const dir = fs.mkdtempSync('/tmp/rb-ui-')
const flags = ['--state-dir',dir]
const children = []
const sleep = n => new Promise(resolve=>setTimeout(resolve,n))
function start(mode) {
  const cmd = spawn(bin,[mode,...flags],{cwd:root,stdio:['ignore','pipe','inherit']})
  children.push(cmd)
  return cmd
}
function call(op,first,...args) {
  return JSON.parse(execFileSync(bin,[op,...(first?[first]:[]),...flags,...args],{cwd:root,stdio:['ignore','pipe','pipe']}))
}
async function stop(c) {
  if(c.exitCode!==null||c.signalCode)return
  const exited=once(c,'exit')
  c.kill('SIGTERM')
  await exited
}
async function main(){
  fs.copyFileSync(path.join(root,'examples/broker.toml'),path.join(dir,'broker.toml'))
  start('serve')
  for(let i=0;i<200&&!fs.existsSync(path.join(dir,'broker.sock'));i++)await sleep(20)
  const web=start('web')
  const [message]=await once(web.stdout,'data')
  const url=message.toString().trim()
  const browser=await chromium.launch({channel:'chrome',headless:true})
  const page=await browser.newPage({viewport:{width:1380,height:940},locale:'ru-RU'})
  const bugs=[]
  page.setDefaultTimeout(7500)
  page.on('pageerror',err=>bugs.push(err.stack||err.message))
  let injecting503=false
  page.on('console',m=>{
    if(m.type()==='error'&&!(injecting503&&m.text().includes('503')))bugs.push(m.text())
  })
  const shot=async n=>{if(shots)await page.screenshot({path:path.join(shots,n+'.png'),fullPage:page.viewportSize().width>480})}
  try {
    await page.goto(url)
    await page.locator('#overview .stats').waitFor()
    assert(!page.url().includes('access='))
    await shot('empty')
    const submit=(workload,name,...argv)=>call('submit',workload,'--json','--root',dir,'--task-id',name,'--',...argv)
    const a=submit('build','Android · сборка','/bin/sleep','90')
    const b=submit('video','Видео · превью','/bin/sleep','90')
    const c=submit('build','Android · тесты','/bin/echo','secretargument')
    assert.equal(c.state,'queued')
    const s=call('acquire',null,'--type','phone','--task-id','Проверка APK')
    const g=call('confirm',s['acquire-id'])
    assert(g['lease-id'])
    await page.getByText('Рабочий каталог занят').waitFor()
    await page.getByText('Проверка APK').waitFor()
    const clock=page.locator('#overview [data-since]').first()
    const moment=await clock.textContent()
    await page.waitForFunction(t=>document.querySelector('#overview [data-since]')?.textContent!==t,moment)
    await shot('overview')
    await page.getByRole('button',{name:'Android · тесты'}).click()
    await page.getByText('Сведения о задаче').waitFor()
    const queue=page.locator('#queue-detail')
    await queue.getByText('Ожидание запуска').waitFor()
    assert.equal(await queue.locator('.holder').count(),2)
    const snapshot=await queue.textContent()
    for(const text of ['Рабочий каталог занят','Все слоты пула заняты',a['job-id'],b['job-id'],'Видео · превью','Недостаточно данных'])
      assert(snapshot.includes(text),text)
    assert(!snapshot.includes(dir))
    await page.locator('#memory-detail').getByText('Исход немедленного старта неизвестен.').waitFor()
    assert(!(await page.locator('dialog').textContent()).includes('secretargument'))
    await page.keyboard.press('Escape')
    await page.locator('nav a[href="#history"]').click()
    await page.getByRole('heading',{name:'История задач',exact:true}).waitFor()
    await page.locator('#memory-summary').waitFor()
    await shot('history')
    await page.locator('select[name=workload]').selectOption('video')
    await page.getByRole('button',{name:'Показать'}).click()
    await page.waitForFunction(()=>document.querySelectorAll('#report tbody tr').length===1)
    await page.locator('[data-history=leases]').click()
    await page.locator('#report button[data-lease]').first().waitFor()
    // Keep an old response pending while changing history sections.
    let resume
    const hold=new Promise(resolve=>{resume=resolve})
    const delayed=url=>url.pathname==='/api/v1/leases/'+s['acquire-id']
    await page.route(delayed,async route=>{await hold;await route.continue()},{times:1})
    const started=page.waitForRequest(r=>delayed(new URL(r.url())))
    const returned=page.waitForResponse(r=>delayed(new URL(r.url())))
    await page.locator('#report button[data-lease]').click()
    await started
    await page.locator('[data-history=jobs]').click()
    resume()
    await returned
    await page.locator('#memory-summary').waitFor()
    assert(!await page.locator('dialog').isVisible())

    // Give the first page a cursor, fail its first use, then retry it.
    const leases=url=>url.pathname==='/api/v1/leases'
    const offsets=[]
    await page.route(leases,async route=>{
      const before=new URL(route.request().url()).searchParams.get('before')
      if(before==='0'){
        const response=await route.fetch()
        const data=await response.json()
        return route.fulfill({json:{...data,next:data.leases[0].sequence}})
      }
      offsets.push(before)
      if(offsets.length===1)return route.fulfill({status:503,json:{reason:'broker_unavailable'}})
      return route.fulfill({json:{leases:[]}})
    })
    await page.locator('[data-history=leases]').click()
    injecting503=true
    await page.locator('#next').click()
    await page.locator('#issue').waitFor()
    await page.locator('#next').click()
    await page.getByText('Нет аренд',{exact:true}).waitFor()
    injecting503=false
    assert.equal(offsets.length,2)
    assert.equal(offsets[0],offsets[1])
    await page.unroute(leases)
    await page.locator('#prev').click()
    await page.locator('#report button[data-lease]').waitFor()
    await page.locator('#filters [name=acquire-id]').fill('bad_id')
    await page.getByRole('button',{name:'Показать'}).click()
    await page.locator('#lease-filter-error').waitFor()
    assert.equal(await page.locator('#report tbody tr').count(),0)
    assert.equal(await page.locator('#health').textContent(),'На связи')
    await page.locator('#filters [name=acquire-id]').fill(s['acquire-id'])
    const filtered=page.waitForResponse(r=>r.url().includes('/api/v1/leases?')&&r.url().includes(s['acquire-id']))
    await page.getByRole('button',{name:'Показать'}).click()
    assert.equal((await (await filtered).json()).leases.length,1)
    const timeline=page.waitForResponse(r=>r.url().includes('/api/v1/leases/'+s['acquire-id']))
    await page.locator('#report button[data-lease]').click()
    await page.locator('#timeline').getByText('Выдано',{exact:true}).waitFor()
    const events=await (await timeline).text()
    assert(!events.includes(g['lease-id'])&&!events.includes('"connection"')&&!events.includes('"record"'))
    assert(events.includes('"kind":"state"'))
    await shot('lease')
    await page.keyboard.press('Escape')
    await page.locator('[data-history=jobs]').click()
    await page.locator('#memory-summary').waitFor()
    await page.locator('nav a[href="#settings"]').click()
    await page.locator('[name=capacity]').fill('1')
    await page.getByText('Проверить изменения').click()
    await page.locator('dialog').getByText('Проверка изменений',{exact:true}).waitFor()
    assert((await page.locator('dialog').textContent()).includes('подождут'))
    await page.getByText('Применить').click()
    await page.getByText('Настройки сохранены').waitFor()
    assert(fs.readFileSync(path.join(dir,'broker.toml'),'utf8').includes('capacity = 1'))
    await shot('settings')
    await page.locator('nav a[href="#overview"]').click()
    await page.getByText('2 из 1 занято').waitFor()
    for (const width of [390,320]) {
      await page.setViewportSize({width,height:844})
      for(const key of ['overview','history','settings']){
        await page.locator('nav a[href="#'+key+'"]').click()
        await page.locator('#'+key+' .card').first().waitFor()
        if(width===390&&key==='overview')await shot('mobile')
        assert(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth),'mobile overflow on '+key+' at '+width)
        if(key==='history'){
          await page.locator('[data-history=leases]').click()
          await page.locator('#report button[data-lease]').click()
          await page.locator('#timeline').waitFor()
          assert(await page.locator('dialog').evaluate(el=>el.scrollWidth<=el.clientWidth),'lease overflow at '+width)
          await page.keyboard.press('Escape')
          await page.locator('[data-history=jobs]').click()
          await page.locator('#report button[data-job]').first().click()
          await page.locator('#memory-detail').waitFor()
          assert(await page.locator('dialog').evaluate(el=>el.scrollWidth<=el.clientWidth),'memory overflow at '+width)
          await page.keyboard.press('Escape')
        }
      }
    }
    await stop(web)
    await page.getByText('Панель остановлена.',{exact:false}).waitFor()
    assert.equal(await page.locator('#refresh').isDisabled(),true)
    call('cancel',a['job-id'],'--json')
    await sleep(200)
    assert.equal(call('status',c['job-id'],'--json').state,'queued')
    call('cancel',b['job-id'],'--json')
    assert.equal(call('wait',c['job-id'],'--json').state,'succeeded')
    const ticket=path.join(dir,'ticket.json')
    fs.writeFileSync(ticket,JSON.stringify(g),{mode:0o600})
    call('release',null,'--lease-file',ticket)
    assert.equal(call('wait',g['acquire-id']).state,'released')
    assert.deepEqual(bugs,[])
    console.log('UI OK: live queue, offer, history, details, filters, settings, responsive layout, independent shutdown')
  }catch(e){
    console.error('UI failure',e.message,bugs)
    console.error((await page.locator('body').innerText()).slice(0,800))
    await shot('failure')
    process.exitCode=1
  }finally{await browser.close()}
}
main().catch(e=>{console.error(e.message);process.exitCode=1}).finally(async()=>{
  for(const p of children.reverse())await stop(p)
  fs.rmSync(dir,{recursive:true,force:true})
})
