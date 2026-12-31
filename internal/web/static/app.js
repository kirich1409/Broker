'use strict'
const $ = selector => document.querySelector(selector)
const $$ = selector => [...document.querySelectorAll(selector)]
const esc = v => String(v ?? '').replace(/[&<>"']/g, c =>
  ({'&':'&amp;', '<':'&lt;', '>':'&gt;', '"':'&quot;', "'":'&#39;'})[c])
const paths = {
  grid:'M3 3h7v7H3z M14 3h7v7h-7z M3 14h7v7H3z M14 14h7v7h-7z',
  history:'M3 4v6h6 M3 10a9 9 0 1 1 2 8 M12 7v5l3 2',
  settings:'M3 6h7m4 0h7M3 12h2m4 0h12M3 18h11m4 0h3 M14 6a2 2 0 1 1-4 0 2 2 0 1 1 4 0 M9 12a2 2 0 1 1-4 0 2 2 0 1 1 4 0 M18 18a2 2 0 1 1-4 0 2 2 0 1 1 4 0',
  refresh:'M20 5v6h-6 M4 19v-6h6 M20 11a8 8 0 0 0-14-4 M4 13a8 8 0 0 0 14 4',
  slots:'M3 4h18v6H3z M3 14h18v6H3z M6 7h1 M6 17h1 M11 7h6 M11 17h6',
  queue:'M3 6h15 M3 12h6 M3 18h5 M21 16a5 5 0 1 1-10 0 5 5 0 1 1 10 0 M16 13v3l2 1',
  phone:'M7 2h10a1.5 1.5 0 0 1 1.5 1.5v17A1.5 1.5 0 0 1 17 22H7a1.5 1.5 0 0 1-1.5-1.5v-17A1.5 1.5 0 0 1 7 2 M10 5h4 M11 19h2',
  chip:'M5 5h14v14H5z M9 9h6v6H9z M9 2v3m6-3v3 M9 19v3m6-3v3 M2 9h3m-3 6h3 M19 9h3m-3 6h3',
  arrow:'M4 12h16 M14 6l6 6-6 6', right:'m9 6 6 6-6 6',
  clock:'M21 12a9 9 0 1 1-18 0 9 9 0 1 1 18 0 M12 6v6l4 2',
  camera:'M3 7h4l2-3h6l2 3h4v13H3z M16 13a4 4 0 1 1-8 0 4 4 0 1 1 8 0',
  link:'M8 5v6a4 4 0 1 0 8 0V5 M6 5h12 M10 2v3 M14 2v3 M12 15v7',
  close:'m6 6 12 12M6 18 18 6', plus:'M12 5v14M5 12h14',
  ok:'m5 12 5 5L20 6', copy:'M8 8h12v13H8z M4 16V4h11',
  activity:'M2 12h4l3-9 6 18 3-9h4', storage:'M5 3h14l3 11v6H2v-6z M2 14h20 M6 17h2',
  blank:'M3 4h18v16H3z M3 14h5l2 3h4l2-3h5'
}
function icon(name) {
  return `<svg class="ico" viewBox="0 0 24 24" aria-hidden="true"><path d="${paths[name]}"/></svg>`
}
const symbol = (name, tint='') => `<span class="symbol ${tint}">${icon(name)}</span>`
$$('[data-icon]').forEach(node => node.insertAdjacentHTML('afterbegin', icon(node.dataset.icon)))

const labels = {
  queued:'В очереди', starting:'Запуск', running:'В работе', publishing:'Публикация',
  succeeded:'Успешно', failed:'Ошибка', timed_out:'Таймаут', cancelled:'Отменено',
  interrupted:'Прервано', free:'Свободно', cold:'Готов к запуску', unavailable:'Недоступно',
  offline:'Нет связи', empty:'Нет устройств', busy:'Занято', offered:'Предложено',
  preparing:'Подготовка', granted:'Выдано', releasing:'Очистка', quarantined:'Изолировано',
  expired:'Истекло', released:'Возвращено', unknown:'Неизвестно'
}
const reasons = {
  released:'Возврат по запросу', offer_expired:'Предложение не подтверждено вовремя',
  ttl_expired:'Истёк срок аренды', prepare_failed:'Не удалось подготовить ресурс',
  prepare_timeout:'Истекло время подготовки', storage_failure:'Сбой хранилища',
  reconciliation_failed:'Не удалось подтвердить аренду после перезапуска', unknown:'Причина неизвестна',
  workspace_busy:'Рабочий каталог занят', pool_full:'Все слоты пула заняты',
  disk_low:'Недостаточно места',disk_unavailable:'Не удалось измерить свободное место',disk_recovering:'Проверяем восстановление запаса',
  storage_unavailable:'Не удалось сохранить данные заявки',
  memory_pressure:'Критическое давление памяти', swap_activity:'Интенсивный обмен со swap',
  device_unavailable:'Ожидание устройства', workspace_changed:'Поменялся каталог запуска',
  execution_timeout:'Истекло время выполнения', nonzero_exit:'Ненулевой код завершения',
  cancelled:'Отмена по запросу', broker_restart:'Перезапуск брокера', broker_shutdown:'Остановка брокера',
  lease_inactive:'Аренда завершена',lease_lost:'Связь с устройством потеряна',provider_lost:'Экземпляр не подтверждён',process_cleanup_pending:'Ожидание остановки процессов',disk_reserve:'Осталось мало места для служебных записей', artifact_missing:'Не найден обязательный файл',
  artifact_quota_exceeded:'Недостаточно места в квоте артефактов', spawn_failed:'Команду не удалось запустить',
  cleanup_unconfirmed:'Очистка не подтверждена', signal:'Завершено сигналом',
  config_conflict:'TOML изменился. Обновите настройки перед сохранением.',
  invalid_toml:'Внешнее изменение TOML содержит ошибку. Действует последняя корректная конфигурация.',
  config_rejected:'Новая конфигурация конфликтует с действующими резервами.',
  provider_restart_required:'Для изменения команд провайдеров перезапустите брокер.',
  session_required:'Откройте одноразовую ссылку из терминала, где запущен broker web.',
  login_expired:'Ссылка уже использована. Вернитесь в первую вкладку или перезапустите broker web.',
  broker_unavailable:'Нет связи с брокером. Проверьте, что процесс broker serve запущен.',
  invalid_params:'Проверьте значения полей.', busy:'Брокер занят. Повторите через несколько секунд.'
}
const reason = key => Object.hasOwn(reasons,key) ? reasons[key] : key
const fmt = new Intl.NumberFormat('ru-RU',{maximumFractionDigits:1})
const num = n => fmt.format(n)
const clock = ms => new Date(ms).toLocaleTimeString('ru-RU',{hour:'2-digit',minute:'2-digit',second:'2-digit'})
const stamp = ms => ms ? new Date(ms).toLocaleString('ru-RU') : '—'
function elapsed(ms) {
  if (ms == null) return '—'
  ms = Math.max(0,ms)
  if (ms < 1000) return Math.round(ms)+' мс'
  if (ms < 60000) return num(ms/1000)+' с'
  if (ms < 3600000) return Math.floor(ms/60000)+' мин '+Math.floor(ms/1000%60)+' с'
  return Math.floor(ms/3600000)+' ч '+Math.floor(ms/60000%60)+' мин'
}
const size = n => n==null ? '—' : n>=1073741824 ? num(n/1073741824)+' ГиБ' :
  (n>=1048576 ? num(n/1048576)+' МиБ' : (n>=1024?num(n/1024)+' КиБ':n+' Б'))
function diskWait(item) {
  const d=item['disk-wait']
  if(!d)return ''
  const role={workspace:'Рабочий каталог',state:'Состояние брокера',artifacts:'Артефакты',provider:'Данные провайдера'}
  const percent=d['minimum-percent']
  const minimum=percent==null?size(d['minimum-bytes']):percent+'%'+(d['minimum-bytes']?' ('+size(d['minimum-bytes'])+')':'')
  return `<small>${esc(role[d.volume])} · свободно ${esc(size(d['available-bytes']))}, минимум ${esc(minimum)}. Замеры подряд не ниже минимума — ${esc(d['good-samples'])} из ${esc(d['required-samples'])}, интервал от ${esc(elapsed(d['interval-ms']))}.</small>`
}
function badge(state) {
  const tone = ['succeeded','free','granted','released'].includes(state) ? 'good' :
    ['queued','offered','preparing','releasing'].includes(state) ? 'warn' :
    ['running','starting','publishing','busy'].includes(state) ? 'run' :
    ['failed','timed_out','interrupted','quarantined','offline'].includes(state) ? 'bad' : ''
  return `<span class="pill ${tone}"><i></i>${esc(labels[state]||state)}</span>`
}
function empty(kind,title,note='') {
  return `<div class="empty">${symbol(kind)}<h3>${esc(title)}</h3>${note?`<p>${note}</p>`:''}</div>`
}
function metric(title,kind,tint,n,unit='',counter=false) {
  return `<article class="card metric"><div class="metric-label">${symbol(kind,tint)}${title}</div>
    <div class="number">${n}<small class="${counter?'':'unit'}">${unit}</small></div></article>`
}
function card(title,body,action='',cls='') {
  return `<article class="card ${cls}"><div class="card-head"><h2>${title}</h2>${action}</div>${body}</article>`
}
function error(msg) {$('#issue').textContent=msg;$('#issue').hidden=!msg}
let toastTimer
function toast(text) {
  $('#toast').textContent=text;$('#toast').hidden=false
  clearTimeout(toastTimer);toastTimer=setTimeout(()=>$('#toast').hidden=true,3500)
}

let stopped=false,csrf,stream,page,epoch=0,refreshTimer,refreshing=false,dirty=false,config,activeTab='open'
const sections = {overview:'Обзор',history:'История',settings:'Настройки'}
async function api(path,body) {
  const opts = body ? {method:'PATCH',headers:{'Content-Type':'application/json','X-Broker-CSRF':csrf},body:JSON.stringify(body)} : {}
  const r = await fetch('/api/v1/'+path,opts)
  if (!r.ok) {
    const data = await r.json().catch(()=>({}))
    let msg = reason(data.reason)||'Не удалось получить данные'
    if (data.reason==='invalid_params' && data.message) msg+=' '+data.message.replace('invalid parameters: ','')
    throw Object.assign(new Error(msg),{status:r.status})
  }
  return r.json()
}
function live(ok) {
  $('#dot').className=ok?'live':'down'
  $('#health').textContent=ok?'На связи':'Нет связи'
}
function connect() {
  stream?.close()
  stream = new EventSource('/api/v1/events')
  stream.onopen = ()=>live(true)
  stream.onerror = ()=>live(false)
  stream.addEventListener('shutdown',()=>{
    stopped=true
    epoch++
    stream.close()
    clearTimeout(refreshTimer)
    live(false)
    $('#refresh').disabled=true
    error('Панель остановлена. Запустите broker web и откройте новую ссылку.')
  })
  stream.addEventListener('change',()=>{if(page==='overview') schedule()})
}
function schedule(){
  if(!refreshTimer)refreshTimer=setTimeout(()=>{refreshTimer=null;refresh()},350)
}
async function refresh(){
  if(stopped)return
  if(page==='history'&&!$('#lease-filter-error').hidden)return
  if (refreshing) {dirty=true;return}
  refreshing=true
  const now=++epoch
  $('#refresh').disabled=true
  try {
    let render
    if (page==='overview') render=await overview()
    if (page==='history') render=await report()
    if (page==='settings') render=await settings()
    if (now!==epoch) return
    error('')
    render()
    rollbackPage=null
    $('#stamp').textContent='Обновлено в '+clock(Date.now())
    live(true)
  } catch(e) {
    if(now===epoch){
      rollbackPage?.()
      rollbackPage=null
      error(e.message)
      if(!e.status||e.status>=500)live(false)
    }
  }
  finally {
    $('#refresh').disabled=stopped
    refreshing=false
    if(dirty){dirty=false;schedule()}
  }
}
function route() {
  detailVersion++
  const name=location.hash.slice(1)
  page=Object.hasOwn(sections,name)?name:'overview'
  epoch++
  if(refreshTimer){clearTimeout(refreshTimer);refreshTimer=null}
  $('dialog').close()
  $('#page-title').textContent=sections[page]
  document.title=sections[page]+' · Resource Broker'
  for(const key of Object.keys(sections)) $('#'+key).hidden=key!==page
  $$('nav a').forEach(node=>node.toggleAttribute('aria-current',node.hash==='#'+page))
  if(page==='history'){cursor=0;previous=[];readFilters()}
  refresh()
}

const plural=new Intl.PluralRules('ru')
const noun=(n,singular,few,many)=>({one:singular,few,many})[plural.select(n)]||many

function chart(m,overviewMode) {
  const peak=Math.max(2,...m.buckets.map(b=>b.count))
  const step=Math.ceil(peak/2)
  const w=660,h=131,base=134
  const lines=[0,1,2].map(i=>{
    const y=base-i*h/2
    return `<path class="grid" d="M37 ${y}H${w}"/>`
  }).join('')
  const date = t => m.to-m.from>86400000 ?
    new Date(t).toLocaleDateString('ru-RU',{day:'2-digit',month:'2-digit'}) : clock(t).slice(0,5)
  const at=i=>m.from+(m.to-m.from)*i/24
  const bars=m.buckets.map((b,i)=>{
    const x=41+i*26
    let y=base,rects=''
    for(const [count,color] of [[b.success,'#129b78'],[b.failed,'#eb8273'],[b.count-b.success-b.failed,'#c9d4df']]){
      if(!count)continue
      const height=Math.max(.6,h*count/(step*2))
      y-=height
      rects+=`<rect x="${x}" y="${y}" width="17" rx="${Math.min(3,height/3)}" height="${height}" fill="${color}"/>`
    }
    return `<g class="bar-group"><title>${date(at(i))} – ${date(at(i+1))} · Всего ${b.count} · Успешно ${b.success} · Ошибок ${b.failed}</title>${rects}</g>`
  }).join('')
  const labels=[0,6,12,18,24].map(i=>`<span>${date(at(i))}</span>`).join('')
  const body=`<div class="chart-summary"><b>${num(m.total)}</b><span>${noun(m.total,'задача','задачи','задач')} за период</span></div>
    <div class="chart-body"><figure class="chart" aria-label="Принятые задачи по времени">
    <div class="plot"><div class="ticks" aria-hidden="true"><span>${num(2*step)}</span><span>${num(step)}</span><span>0</span></div>
    <svg viewBox="37 0 624 140" preserveAspectRatio="none" role="img">${lines}${bars}</svg></div>
    ${m.total?'':'<div class="chart-note"><span>За этот период задач нет</span></div>'}
    <div class="labels">${labels}</div></figure></div>
    <div class="chart-caption"><div class="legend"><span><i></i>Успешно</span>
      <span><i class="fail"></i>С ошибкой</span><span><i class="other"></i>Остальные</span></div>
    ${overviewMode?`<a href="#history" class="link">История ${icon('arrow')}</a>`:''}</div>`
  return card('Активность',body,`<span class="muted">${overviewMode?'Последние 24 часа':'По времени приёма'}</span>`)
}

function jobTable(jobs,compact=false) {
  if(!jobs.length)return empty('blank','Нет задач',compact?'Здесь появятся команды, отправленные через брокер.':'Попробуйте изменить период или фильтры.')
  return `<div class="scroller"><table class="${compact?'compact':'history-table'}">
    <thead><tr><th>Задача</th><th>Статус</th><th class="optional">Класс</th>
    ${compact?'':'<th>Принята</th><th>Ожидание</th>'}
    <th>${compact?'Время':'Выполнение'}</th>${compact?'':'<th>Прогноз → Пик группы</th>'}<th class="optional"></th></tr></thead>
    <tbody>${jobs.map(j=>{
      const wait=j['wait-ms']??(Date.now()-j['accepted-at-ms'])
      const duration=j['duration-ms']??(j['started-at-ms']&&!j['finished-at-ms']?Date.now()-j['started-at-ms']:null)
      const since=compact&&!j['finished-at-ms']?(j['started-at-ms']||j['accepted-at-ms']):0
      const details=j.queue?.reasons?.length?j.queue.reasons.map(reason):
        [j['cleanup-pending']?'Ресурс заблокирован':reason(j.reason)].filter(Boolean)
      return `<tr data-id="${esc(j['job-id'])}"><td><button class="name plain" data-job="${esc(j['job-id'])}">${esc(j['task-id']||j.tool)}</button>
        <small class="mono">${esc(j['job-id'].slice(0,12))}</small></td>
        <td>${badge(j.state)}${j.queue?` <span class="place">№ ${j.queue.position}</span>`:''}
          ${details.map(text=>`<small>${esc(text)}</small>`).join('')}${diskWait(j)}</td>
        <td class="optional" data-label="Класс и пул"><span class="tag">${esc(j.workload)}</span>${compact?'':`<small>${esc(j.pool)}</small>`}</td>
        ${compact?'':`<td data-label="Принята">${stamp(j['accepted-at-ms'])}</td><td data-label="Ожидание">${elapsed(wait)}</td>`}
        <td data-label="Выполнение" data-since="${since}">${elapsed(compact&&j.state==='queued'?wait:duration)}</td>
        ${compact?'':`<td data-label="Прогноз → Пик группы" class="ram-cell">${memoryCell(j)}</td>`}<td class="optional">${icon('right')}</td></tr>`
    }).join('')}</tbody></table></div>`
}

function poolCard(v) {
  return card('Вычислительные пулы',v.pools.map(p=>{
    const n=Math.min(60,p.capacity)
    const segments=Array.from({length:n},(_,i)=>`<span class="${i<p.used*n/p.capacity?'on':''}"></span>`).join('')
    return `<div class="pool"><div class="between"><strong>${esc(p.name)}</strong>
      <div class="small ${p.used>p.capacity?'overflow':''}">${p.used} из ${p.capacity} занято</div></div>
      <div class="segments">${segments}</div>
      <div class="tagline">${p.workloads.map(k=>`<span class="tag">${esc(k)}</span>`).join('')}
      ${p.queued?`<span class="small">В очереди · ${p.queued}</span>`:''}</div></div>`
  }).join('')+`<div class="footer between"><span>Артефакты</span><b>${size(v['artifact-bytes'])} из ${size(v['quota-bytes'])}</b></div>`,
  `<a class="link" href="#settings" title="Настройки пулов" aria-label="Настройки пулов">${icon('settings')}</a>`)
}

function guardCard(g) {
  if(!g)return ''
  const problems={
    warming_up:'Собираем первые замеры.', stale:'Нет свежих замеров.',
    pressure_unavailable:'Уровень давления недоступен.', swap_unavailable:'Скорость обмена недоступна.',
    signals_unavailable:'Оба сигнала недоступны.', recovering:'Проверяем стабильность замеров.'
  }
  const title=g.state==='paused'?'Пауза новых запусков':
    g.state==='fallback'?'Допуск по обычным правилам':'Наблюдение'
  const note=g.state==='paused'?`${esc(reason(g.reason))}. Новые команды и холодные запуски ждут в очереди. Текущие задачи продолжают работу. Готовые устройства доступны.`:
    g.state==='fallback'?'Из-за пропусков в замерах защита больше не задерживает запуск.':''
  const rate=g['swap-bytes-per-second']
  return card('Защита памяти',`<div class="card-body" data-pressure-guard>
    <strong class="${g.state==='paused'?'pill warn':''}">${title}</strong>
    ${note?`<div>${note}</div>`:''}
    ${g.degraded?`<div class="sub">${esc(problems[g.problem]||'Данные неполные.')}</div>`:''}
    <div class="sub">Давление · ${pressure(g['pressure-level'])}</div>
    <div class="sub">Обмен со swap · ${rate==null?'Нет данных':size(rate)+'/с'}</div>
    ${g['at-ms']?`<div class="sub">Последний замер · ${clock(g['at-ms'])}</div>`:''}
    </div>`)
}

function providers(s) {
  const resources=s.resources.map(r=>`<div class="resource">${symbol(r.type==='camera'?'camera':r.type?'phone':'link')}
    <div><div class="name">${esc(r.provider)}</div>
    <div class="sub">${[r.type,...(r.tags||[])].filter(Boolean).map(esc).join(' · ')||'Провайдер'}</div></div>${badge(r.state)}</div>`)
  const requests=s.requests.map(r=>`<div class="resource">
    ${symbol('clock')}<div><button class="name plain" data-lease="${esc(r['acquire-id'])}">${esc(r['task-id']||r['acquire-id'].slice(0,12))}</button>
    <div class="sub">${r['in-use']?'Используется командой':r['expires-at']&&r.state==='granted'?'До '+clock(r['expires-at']):r['confirm-by']?'Подтвердить до '+clock(r['confirm-by']):esc(reason(r.reason))}${diskWait(r)}</div></div>
    ${badge(r.state)}</div>`)
  const body=resources.length?`<div class="card-body">${resources.join('')}</div>`:
    empty('link','Нет подключённых провайдеров','Укажите драйверы в <code>broker.toml</code>.')
  return card('Устройства и провайдеры',body)+
    (requests.length?card('Аренды',`<div class="card-body">${requests.join('')}</div>`):'')
}

async function overview() {
  const [v,m,last]=await Promise.all([api('overview'),api('metrics'),api('jobs?limit=6')])
  const sum=k=>v.pools.reduce((n,p)=>n+p[k],0)
  const leases=v.leases.requests.filter(q=>q.state==='granted').length
  const stats=metric('Занятые слоты','slots','',sum('used'),'/ '+sum('capacity'),true)+
    metric('В очереди','queue','amber',sum('queued'))+
    metric('Активные аренды','phone','blue',leases)+
    metric('Память брокера','chip','purple',v['rss-bytes']?num(v['rss-bytes']/1048576):'—','МиБ')
  const controls=`<div class="switch">
    <button class="${activeTab==='open'?'selected':''}" data-tab="open">Текущие</button>
    <button class="${activeTab==='last'?'selected':''}" data-tab="last">Последние</button></div>`
  const rows=activeTab==='open'?[...v.active.jobs].reverse():last.jobs
  const tasks=card('Задачи',jobTable(rows,true)+(activeTab==='open'&&v.active.next?'<div class="footer">Показаны 100 последних задач</div>':''),controls)
  return ()=>{
    if(v.problem)error(reason(v.problem))
    $('#overview').innerHTML=`<div class="stack"><div class="stats">${stats}</div>
    <div class="columns"><div class="stack">${chart(m,true)}${tasks}</div>
    <div class="stack">${guardCard(v['pressure-guard'])}${poolCard(v)}${providers(v.leases)}
      <div class="between muted"><span>Брокер работает</span><span>${elapsed(v['uptime-ms'])}</span></div>
    </div></div></div>`
  }
}

let cursor=0,previous=[],filter={},historyKind='jobs',rollbackPage=null,detailVersion=0
function changeHistory(kind){
  if(kind===historyKind)return
  historyKind=kind
  for(const node of $$('[data-history]')){
    node.classList.toggle('selected',node.dataset.history===kind)
    node.setAttribute('aria-pressed',String(node.dataset.history===kind))
  }
  const period=$('#filters').elements.period
  if(period.value==='undated')period.value='24'
  for(const el of $$('#filters [data-for]'))el.hidden=el.disabled=el.dataset.for!==kind
  $('#report').innerHTML=''
  readFilters()
  refresh()
}
function readFilters(){
  epoch++
  detailVersion++
  rollbackPage=null
  const q=Object.fromEntries(new FormData($('#filters')))
  const to=Date.now()+1
  filter=q.period==='undated'?{...q,undated:true}:{...q,from:to-Number(q.period)*3600000,to}
  if(q['acquire-id']!=null)filter['acquire-id']=q['acquire-id'].trim()
  const invalid=!!filter['acquire-id']&&!/^acq_[A-Za-z0-9_-]{1,120}$/.test(filter['acquire-id'])
  const id=$('#filters').elements['acquire-id']
  id.setAttribute('aria-invalid',String(invalid))
  $('#lease-filter-error').hidden=!invalid
  if(invalid){
    error('')
    $('#report').replaceChildren()
    id.focus()
  }
  delete filter.period
  cursor=0
  previous=[]
}
function options(values,selected,hint) {
  const keys=new Set(values)
  if(selected)keys.add(selected)
  return (hint?`<option value="">${esc(hint)}</option>`:'')+
    [...keys].map(k=>`<option value="${esc(k)}" ${selected===k?'selected':''}>${esc(k)}</option>`).join('')
}
function stateOptions(){
  return '<option value="">Все статусы</option>'+['queued','starting','running','publishing','succeeded','failed','cancelled','timed_out','interrupted']
    .map(k=>`<option value="${k}">${labels[k]}</option>`).join('')
}
async function report(){
  const q=new URLSearchParams(filter)
  if(historyKind==='leases')return leaseReport(q)
  const [v,m,p]=await Promise.all([api('settings'),api('metrics?'+q),api('jobs?'+q+'&before='+cursor)])
  const metrics=metric('Запуски','activity','',m.runs)+metric('Среднее ожидание','queue','amber',elapsed(m['mean-wait-ms']))+
    metric('Среднее выполнение','clock','blue',elapsed(m['mean-duration-ms']))+
    metric('Пик RSS','chip','purple',size(m['max-rss-bytes']))
  const outcomes=Object.entries(m.states).sort((a,b)=>b[1]-a[1]).map(([state,n])=>
    `<button type="button" class="outcome" data-state="${esc(state)}">${badge(state)}<b>${num(n)}</b></button>`).join('')
  const status=card('По статусу',`<div class="card-body outcomes">
    ${outcomes||'<p class="muted">Нет данных за выбранный период</p>'}</div>
    <div class="footer">RSS измерен у ${m.measured} из ${m.runs} запусков. Учитывается основной процесс.</div>`)
  return ()=>{
    for(const [key,field,hint] of [['workload','workloads','Все классы'],['pool','pools','Все пулы']]){
      const el=$('#filters').elements[key]
      const historical=p.jobs.map(j=>j[key])
      el.innerHTML=options([...Object.keys(v.config[field]),...historical],el.value||filter[key],hint)
    }
    $('#report').innerHTML=`<div class="stack"><div class="stats">${metrics}</div>
      <div class="columns">${chart(m,false)}${status}</div>
      ${memorySummary(m)}
      ${card('История задач',jobTable(p.jobs)+pager(p.next,m.total))}</div>`
    bindPager(p.next)
  }
}

function pager(next,total){
  return `<div class="pagination"><button type="button" id="prev" ${previous.length?'':'disabled'}>Назад</button>
    <span>Страница ${previous.length+1}${total==null?'':' · Всего '+num(total)}</span>
    <button type="button" id="next" ${next?'':'disabled'}>Далее</button></div>`
}
function bindPager(next){
  const turn=back=>{
    detailVersion++
    const saved=cursor, stack=[...previous]
    rollbackPage=()=>{
      cursor=saved
      previous=stack
      $('#prev').disabled=!previous.length
      $('#next').disabled=!next
    }
    if(back)cursor=previous.pop()||0
    else{previous.push(cursor);cursor=next}
    $('#prev').disabled=$('#next').disabled=true
    refresh()
    $('#filters').scrollIntoView({block:'start'})
  }
  $('#prev').onclick=()=>turn(true)
  $('#next').onclick=()=>turn(false)
}

async function leaseReport(q){
  const p=await api('leases?'+q+'&before='+cursor)
  const hint=filter.undated?'В этих записях нет даты поступления.':'По дате поступления. Для старых записей без даты выберите «Без даты».'
  const table=p.leases.length?`<div class="scroller"><table class="history-table leases">
    <thead><tr><th>Заявка</th><th>Статус</th><th>Поступила</th><th>Ожидание</th>
    <th>Резерв</th><th>После выдачи</th><th>Очистка</th><th></th></tr></thead>
    <tbody>${p.leases.map(l=>{
      const id=l['acquire-id']
      return `<tr data-lease="${esc(id)}">
        <td><button class="name plain" data-lease="${esc(id)}">${esc(l['task-id']||id.slice(0,12))}</button>
          <small class="mono">${esc(l['task-id']?id.slice(0,12):id.slice(12))}</small></td>
        <td>${badge(l.state)}${l.reason?`<small>${esc(reason(l.reason))}</small>`:''}${diskWait(l)}</td>
        <td data-label="Поступила">${stamp(l['accepted-at-ms'])}${!l.events?'<small>Без событий</small>':''}</td>
        <td data-label="Ожидание">${elapsed(l['wait-ms'])}</td><td data-label="Резерв">${elapsed(l['reserved-ms'])}</td>
        <td data-label="После выдачи">${elapsed(l['lease-ms'])}</td><td data-label="Очистка">${elapsed(l['cleanup-ms'])}</td>
        <td>${icon('right')}</td></tr>`
    }).join('')}</tbody></table></div>`:empty('clock','Нет аренд','Измените период или проверьте ID аренды.')
  return ()=>{
    $('#report').innerHTML=card('История аренд',`<p class="sub">${hint}</p>${table}
      <div class="footer">Резерв длится с предложения до освобождения ресурса. Время после выдачи входит в резерв. Активность на устройстве не измеряется.</div>
      ${pager(p.next)}`)
    bindPager(p.next)
  }
}

function eventLine(e){
  const action={renewed:'Срок продлён',resources:'Состав ресурсов изменён',jobs:'Связанные задачи изменены',unknown:'Другое событие'}[e.kind]
  const at=stamp(e['at-ms'])+'.'+String(e['at-ms']%1000).padStart(3,'0')
  const expiry=e.state==='granted'&&e['expires-at-ms']&&!e.jobs?' · До '+stamp(e['expires-at-ms']):''
  return `<li data-sequence="${e.sequence}"><div class="between">${badge(e.state)}<time>${at}</time></div>
    ${action?`<strong>${esc(action)}</strong>`:''}${e.reason?`<p>${esc(reason(e.reason))}</p>`:''}
    <p class="muted">Ресурсов ${num(e.resources)} · Связанных задач ${num(e.jobs)}${expiry}</p></li>`
}
async function leaseDetail(id,version){
  const url='leases/'+encodeURIComponent(id)
  const p=await api(url)
  if(version!==detailVersion)return
  const l=p.lease
  const fields=[
    ['ID аренды',`<code>${esc(id)}</code>`],['Общая задача',esc(l['task-id']||'—')],
    ['Статус',badge(l.state)],['Причина',esc(reason(l.reason)||'—')+diskWait(l)],['Поступила',stamp(l['accepted-at-ms'])],
    ['Всего в очереди',elapsed(l['wait-ms'])],['Весь резерв',elapsed(l['reserved-ms'])],
    ['После выдачи',elapsed(l['lease-ms'])],['Очистка',elapsed(l['cleanup-ms'])]
  ]
  showDialog('Сведения об аренде',`<div class="stack">${list(fields)}
    <p class="sub">Срок после выдачи заканчивается с началом очистки. Время работы на устройстве неизвестно. Прочерк означает, что одна из границ интервала ещё не зафиксирована.</p>
    <section><div class="between"><h3>Хронология</h3><span class="badge">${num(l.events)}</span></div>
    <div id="timeline" aria-live="polite"></div></section>
    <div class="between"><button id="copy">${icon('copy')} Скопировать ID</button><button class="primary" data-close>Закрыть</button></div></div>`)
  copyID(id)
  const timeline=$('#timeline')
  const back=[]
  function events(data,after){
    timeline.innerHTML=data.events.length?`<ol class="timeline">${data.events.map(eventLine).join('')}</ol>
      ${data.next||back.length?`<div class="pagination"><button id="earlier-events" ${back.length?'':'disabled'}>Назад</button>
      <span>Страница ${back.length+1}</span><button id="more-events" ${data.next?'':'disabled'}>Далее</button></div>`:''}`:
      empty('history','Нет записей журнала','Для этой заявки даты переходов неизвестны.')
    async function turn(next){
      const offset=next?data.next:back.at(-1)
      const buttons=[...timeline.querySelectorAll('button')]
      for(const b of buttons)b.disabled=true
      try{
        const result=await api(url+'?after='+offset)
        if(version!==detailVersion||!timeline.isConnected||!$('#detail').open)return
        if(next)back.push(after)
        else back.pop()
        events(result,offset)
        timeline.scrollIntoView({block:'start'})
      }catch(e){if(version===detailVersion){events(data,after);toast(e.message)}}
    }
    const more=timeline.querySelector('#more-events')
    if(more){
      more.onclick=()=>turn(true)
      timeline.querySelector('#earlier-events').onclick=()=>turn(false)
    }
  }
  events(p,0)
}

function copyID(id){
  $('#copy').onclick=async()=>{await navigator.clipboard.writeText(id);$('#copy').textContent='ID скопирован'}
}

function showDialog(title,html) {
  $('#dialog-title').textContent=title
  $('#content').innerHTML=html
  $('#detail').showModal()
  $('#detail').scrollTop=0
}
const list = fields => `<dl>${fields.map(([name,value])=>`<dt>${esc(name)}</dt><dd>${value}</dd>`).join('')}</dl>`
const recommendations={start:'Запустить',wait:'Подождать',insufficient:'Недостаточно данных'}
const explanations={
  history_short:'Нужно хотя бы три сопоставимых запуска.',
  history_unavailable:'Не удалось прочитать историю.',
  shared_jvm_unknown:'Расход общей JVM нельзя уверенно отнести к задаче.',
  host_unavailable:'Нет свежих данных о свободной памяти и давлении.',
  instance_growth_unknown:'Неизвестен возможный рост памяти экземпляров.',
  active_growth_unknown:'Неизвестен возможный рост памяти других задач.',
  memory_pressure:'На узле повышено давление памяти.',
  low_headroom:'Прогноз превышает пробный запас памяти.',
  fits_estimate:'Прогноз укладывается в пробный запас памяти.'
}
const pressure=level=>({1:'Обычное',2:'Повышенное',4:'Критическое'})[level]||'Нет данных'
const signed=n=>n==null?'—':(n>0?'+':n<0?'−':'')+size(Math.abs(n))
function comparison(j){
  const f=j['memory-shadow']?.launch
  const memory=j['group-memory']
  if(f?.outcome==='scored')return signed(f['error-bytes'])
  if(memory?.quality==='partial')return 'Неполный замер'
  if(memory?.quality==='unavailable')return 'Нет замеров'
  if(f?.outcome==='unknown')return 'Исход неизвестен'
  if(f?.outcome==='pending'&&f['growth-bytes']!=null)return 'Ожидаем замер'
  if(!f&&j['memory-shadow']?.blocked)return 'Запуск отложен'
  return f?'Недостаточно данных':'Без прогноза'
}
function memoryCell(j){
  const f=j['memory-shadow']?.launch
  const peak=j['group-memory']?.['peak-footprint-bytes']
  const values=f?.['growth-bytes']!=null||peak!=null?`${size(f?.['growth-bytes'])} → ${size(peak)}`:''
  return `${values}<small class="${f?.['underestimate-bytes']>0?'overflow':''}">${comparison(j)}</small>`
}
function memorySummary(m){
  const z=m['memory-shadow']
  const head='Прогноз памяти'
  if(!z||!m.runs&&!z['blocked-unknown'])return card(head,'<div class="card-body muted">Нет данных для сравнения за выбранный период.</div>')
  const tile=(title,value,note)=>`<div><span>${title}</span><b>${value}</b><small>${note}</small></div>`
  const coverage=z.coverage==null?'—':num(z.coverage*100)+' %'
  const note=`Ожидают замера · ${num(z.pending)} &nbsp; Исход неизвестен · ${num(z.unknown)} &nbsp; Первые блокировки без оценки · ${num(z['blocked-unknown'])}`
  return card(head,`<div class="card-body ram-stats" id="memory-summary">
    ${tile('С прогнозом',coverage,`${num(z.forecasted)} из ${num(m.runs)} запусков`)}
    ${tile('Средняя ошибка',size(z['mean-absolute-error-bytes']),`По модулю · сравнений ${num(z.scored)}`)}
    ${tile('Средняя недооценка',size(z['mean-underestimate-bytes']),`Только заниженные · ${num(z.underestimated)}`)}
    ${tile('Давление выше нормы',z['pressure-measured']?num(z['elevated-pressure']):'—',`С замером узла · ${num(z['pressure-measured'])}`)}
    </div><div class="footer">${note}</div>`,'<span class="badge">Теневой режим</span>')
}

function memoryDetail(j){
  const shadow=j['memory-shadow'],m=j['group-memory']
  const f=shadow?.launch,b=shadow?.blocked
  const explain=item=>`<strong>${esc(recommendations[item.decision]||'Нет рекомендации')}</strong> · ${esc(explanations[item.reason]||'Причина неизвестна.')}`
  const readings=[
    ['Прогноз прироста',size(f?.['growth-bytes'])],
    ['Пик группы',size(m?.['peak-footprint-bytes'])],
    ['Факт минус прогноз',comparison(j)]
  ]
  const stats=readings.map(([label,value])=>`<div><span>${label}</span><b>${value}</b></div>`).join('')
  const h=f?.host
  const fields=f?[
    ['Момент решения',stamp(f['at-ms'])],
    ['Прошлых запусков',f.samples==null?'—':num(f.samples)],
    ['Метод',`<code>${esc(f.version)}</code>`],
    ['Свободно на узле',size(h?.['free-bytes'])],
    ['Пробный запас ОС',size(h?.['reserve-bytes'])],
    ['Рост экземпляров',size(h?.['instance-growth-bytes'])],
    ['Других занятых слотов',h?.['other-jobs']??'—'],
    ['Давление до запуска',pressure(h?.['pressure-level'])]
  ]:[]
  if(f?.outcome==='scored')fields.push(['Недооценка',size(f['underestimate-bytes'])])
  if(m) {
    const coverage=m.quality==='sampled'?'По выборке':m.quality==='partial'?'Неполные данные':'Нет данных'
    fields.push(['Покрытие',coverage],['Замеры',`Учтено ${num(m.samples)}, пропущено ${num(m.missed)}`],
      ['Давление при работе',pressure(m['max-pressure-level'])],
      ['Общие процессы',m['shared-attribution']==='ambiguous'?'Связь неоднозначна':'Связь неизвестна'])
    if(m.samples)fields.push(['Процессов на пике',num(m['processes-at-peak'])])
    if(m['unattributed-peak-bytes']!=null)fields.push(['Пик вне расчёта',`${size(m['unattributed-peak-bytes'])} · процессов ${num(m['unattributed-processes-at-peak'])}`])
  }
  return `<section id="memory-detail" class="stack">
    <div class="between"><h3>Память группы</h3><span class="badge">Теневой режим</span></div>
    <div class="ram-stats">${stats}</div>
    ${f?`<div class="ram-note">${explain(f)}<p>Рекомендация не меняет очередь.</p></div>`:
    `<p class="muted">${b&&!j['started-at-ms']?'Команда ещё не запускалась.':'Прогноз перед запуском не записан.'}</p>`}
    ${b?`<div class="ram-note blocked"><b>Первая блокировка · ${esc(reason(b['blocked-by']))}</b>
      <p>${stamp(b['at-ms'])} · Прогноз ${size(b['growth-bytes'])}</p>
      <p>${explain(b)}</p><p>Исход немедленного старта неизвестен.</p></div>`:''}
    ${fields.length?`<details><summary>Расчёт и качество замеров</summary>${list(fields)}</details>`:''}
    </section>`
}

function queueDetail(j) {
  const q=j.queue
  if(!q)return ''
  const e=q.estimate, holders=q.holders||[]
  const gaps={
    memory_pressure:'Время нормализации давления памяти неизвестно.',
    swap_activity:'Время снижения обмена со swap неизвестно.',
    earlier_jobs:'Впереди есть заявки на те же ресурсы.',
    cleanup_pending:'Время освобождения после очистки неизвестно.',
    history_short:'Пока нет трёх похожих запусков, длившихся дольше текущего.',
    no_blocker:'Сейчас нет видимого удержания.'
  }
  const estimate=e?.['remaining-ms']!=null?
    `Ещё около ${elapsed(e['remaining-ms'])} по данным похожих запусков (не менее ${e.samples})`:
    `Недостаточно данных. ${gaps[e?.reason]||''}`
  const fields=[
    ['Общая очередь',`№ ${q.position} · прошло ${elapsed(q['elapsed-ms'])}`],
    [`Пул ${j.pool}`,`№ ${q['pool-position']} · занято ${q.used} из ${q.capacity}`],
    ['Причины',q.reasons.map(x=>esc(reason(x))).join('<br>')+diskWait(j)]
  ]
  if(q['workspace-id'])fields.push(['ID рабочего дерева',`<code>${esc(q['workspace-id'])}</code>`])
  return `<section class="stack" id="queue-detail">
    <div class="between"><h3>Ожидание запуска</h3><button data-job="${esc(j['job-id'])}">Обновить</button></div>
    ${list(fields)}
    <div class="ram-note"><b>Оценка ожидания</b><p>${esc(estimate)}</p>
      <p>Порядок старта зависит от освобождения ресурсов.</p></div>
    <details ${holders.length<=3?'open':''}><summary>Удерживают ресурсы · ${holders.length}</summary>
      ${holders.map(h=>`<div class="holder">
        <b>${esc(h['task-id']||'Задача без task-id')}</b>
        <button class="plain" data-job="${esc(h['job-id'])}">${esc(h['job-id'])}</button>
        <span>Пул ${esc(h.pool)}${h['workspace-conflict']?' · То же рабочее дерево':''}${h['cleanup-pending']?' · Очистка':''}</span>
      </div>`).join('')}
    </details></section>`
}

async function detail(id,version) {
  const j=await api('jobs/'+encodeURIComponent(id))
  if(version!==detailVersion)return
  const fields=[
    ['Идентификатор',`<code>${esc(id)}</code>`],['Общая задача',esc(j['task-id']||'—')],
    ['Статус',badge(j.state)],...(j.queue?[]:[['Причина',esc(reason(j.reason)||'—')]]),['Команда',esc(j.tool)],
    ['Класс и пул',esc(j.workload+' · '+j.pool)],['Принята',stamp(j['accepted-at-ms'])],
    ['Начало',stamp(j['started-at-ms'])],['Завершение',stamp(j['finished-at-ms'])],
    ...(j.queue?[]:[['Ожидание',elapsed(j['wait-ms']??Date.now()-j['accepted-at-ms'])]]),
    ['Выполнение',elapsed(j['duration-ms'])],['Пик RSS процесса',size(j['peak-rss-bytes'])],
    ['Тип запуска',j.temperature==='hot'?'Тёплый':j.temperature==='cold'?'Холодный':'Неизвестен'],
    ['Код завершения',j['exit-code']??'—'],['Сигнал',j.signal??'—'],
    ['Очистка ожидается',j['cleanup-pending']?'Да':'Нет']
  ]
  showDialog('Сведения о задаче',`<div class="stack">${queueDetail(j)}${memoryDetail(j)}${list(fields)}
    <div class="between"><button id="copy">${icon('copy')} Скопировать ID</button>
    <button class="primary" data-close>Закрыть</button></div></div>`)
  copyID(id)
}

function field(label,key,value,type='text') {
  return `<label>${esc(label)}<input required name="${esc(key)}" type="${type}" ${type==='number'?'min="1" step="1"':''}
    value="${esc(value)}"></label>`
}
function editLine(kind,k,v,pools) {
  const capacity=kind==='pools'
  const value=capacity?field('Слотов','capacity',v??1,'number'):
    `<label>Пул<select name="pool">${options(pools,v)}</select></label>`
  return `<div class="form-line">${field(capacity?'Пул':'Класс','key',k)}${value}
    <button type="button" class="icon" data-remove aria-label="Удалить строку">${icon('close')}</button></div>`
}
function editGroup(title,kind,c) {
  const lines=Object.entries(c[kind]).map(([k,v])=>editLine(kind,k,v.capacity??v.pool,Object.keys(c.pools))).join('')
  return card(title,`<div class="card-body" id="${kind}">${lines}</div>`,
    `<button type="button" class="plain" data-add="${kind}">${icon('plus')} Добавить</button>`)
}
function group(title,fields,note){
  return card(title,`<div class="card-body stack"><div class="fields">${fields}</div><p class="muted">${note}</p></div>`)
}

async function settings() {
  const v=await api('settings')
  const c=v.config
  const timeouts=group('Выполнение команд',field('По умолчанию','execution',c.timeouts.execution)+
    field('Максимум','max-execution',c.timeouts['max-execution']),'Отсчёт начинается с запуска. Для длительности используйте 30s, 5m или 1h.')
  const leases=group('Аренды',field('Срок действия','ttl',c.leases.ttl)+field('На подтверждение','offer',c.leases.offer)+
    field('На подготовку','prepare',c.leases.prepare),'Для прямой работы с устройством агент продлевает аренду через renew.')
  const threshold=c.admission['disk-minimum']
  const disk=group('Свободное место',
    `<label>Минимум<input type="number" required name="disk-value" step="0.01" value="${threshold?parseFloat(threshold):''}"></label>
     <label>Единица<select name="disk-unit">
       ${threshold?'':'<option value="">Оставить '+esc(size(c.admission['disk-minimum-bytes']))+'</option>'}
       <option value="%" ${threshold?.endsWith('%')?'selected':''}>% от ёмкости тома</option>
       <option value="GB" ${threshold?.endsWith('GB')?'selected':''}>ГБ</option>
     </select></label>`,
    'По умолчанию 5% каждого тома. При меньшем остатке новые запуски подождут. 1 ГБ = 1 000 000 000 байт.')
  const storage=group('Хранение',field('Логи','log-retention',c.logs.retention)+
    field('Артефакты','retention',c.artifacts.retention)+field('Квота в байтах','quota-bytes',c.artifacts['quota-bytes'],'number'),
    'Логи хранятся с завершения задачи, артефакты — с публикации. У готовых комплектов дата удаления сохранится.')
  return ()=>{
    config=c
    if(v.problem)error(reason(v.problem))
    $('#settings').innerHTML=`<form id="settings-form" class="stack">
      <div class="form-grid"><div class="stack">
        ${editGroup('Вычислительные пулы','pools',c)}
        ${editGroup('Классы нагрузки','workloads',c)}
        ${timeouts}</div><div class="stack">${leases}${disk}${storage}
        ${card('Правила допуска',`<div class="card-body stack">${list([
          ['Политика','По числу слотов'],['Очередь','BestEffortFIFO'],['Лимит очереди',c.admission['queue-limit']+' '+noun(c.admission['queue-limit'],'заявка','заявки','заявок')]
        ])}<p class="muted">Команды провайдеров и лимит очереди меняются в <code>broker.toml</code>.</p></div>`)}
      </div></div>
      <div class="form-actions"><p class="muted">Текущие задачи продолжают работу. Изменения затронут следующие допуски и новые запросы.</p>
        <button type="button" id="undo">Сбросить</button><button type="submit" class="primary">Проверить изменения</button></div></form>`
    const unit=$('[name="disk-unit"]'),value=$('[name="disk-value"]')
    function updateThreshold(){
      value.disabled=!unit.value
      value.min=unit.value==='%'?'0.01':'0.02'
      value.max=unit.value==='%'?'99.99':'9223372036.85'
    }
    unit.onchange=updateThreshold
    updateThreshold()
    $('#undo').onclick=refresh
    $('#settings-form').onsubmit=event=>{event.preventDefault();preview().catch(e=>{error(e.message);window.scrollTo(0,0)})}
    $('#pools').addEventListener('change',updatePools)
  }
}
function poolNames(){return $$('#pools [name="key"]').map(el=>el.value.trim()).filter(Boolean)}
function updatePools(){
  const names=poolNames()
  for (const select of $$('#workloads select')) select.innerHTML=options(names,names.includes(select.value)?select.value:'')
}
function collect(kind) {
  const obj=Object.create(null)
  for(const line of $$('#'+kind+' .form-line')){
    const [k,v]=line.querySelectorAll('input,select')
    const name=k.value.trim()
    if(!name||Object.hasOwn(obj,name))throw new Error('Для каждого пула и класса нужно уникальное имя.')
    obj[name]=kind==='pools'?{capacity:Number(v.value)}:{pool:v.value}
  }
  return obj
}
async function preview() {
  const f=Object.fromEntries(new FormData($('#settings-form')))
  const patch={
    version:config.version,pools:collect('pools'),workloads:collect('workloads'),
    timeouts:{execution:f.execution,'max-execution':f['max-execution']},
    logs:{retention:f['log-retention']},artifacts:{retention:f.retention,'quota-bytes':Number(f['quota-bytes'])},
    leases:{ttl:f.ttl,offer:f.offer,prepare:f.prepare}
  }
  if(f['disk-unit']){
    const limit=Number(f['disk-value'])+f['disk-unit']
    if(limit!==config.admission['disk-minimum'])patch['disk-minimum']=limit
  }
  const v=await api('settings',{...patch,preview:true})
  const changes=[]
  if(patch['disk-minimum']){
    const previous=config.admission['disk-minimum']??size(config.admission['disk-minimum-bytes'])
    changes.push(['Свободное место',esc(previous)+' → '+esc(patch['disk-minimum'])])
  }
  for(const [section,label,key] of [['pools','Пул','capacity'],['workloads','Класс','pool'],
      ['timeouts','Команды'],['logs','Логи'],['artifacts','Артефакты'],['leases','Аренды']]){
    const before=config[section],after=patch[section]
    for(const k of new Set([...Object.keys(before),...Object.keys(after)])){
      const a=key?before[k]?.[key]:before[k],b=key?after[k]?.[key]:after[k]
      if(a!==b)changes.push([label+' · '+k,esc(a??'—')+' → '+esc(b??'—')])
    }
  }
  if(!changes.length){toast('Значения не изменились');return}
  const over=v.pools.filter(p=>p.used>p.capacity)
  const info=over.length?`Новые запуски в пулах ${over.map(p=>esc(p.name)).join(', ')} подождут освобождения слотов.`:
    'Запущенные задачи сохранят резервы. Настройки будут записаны в broker.toml.'
  showDialog('Проверка изменений',`<div class="stack">${list(changes)}<p class="notice">${info}</p>
    <div class="form-actions"><button data-close>Назад</button><button id="save" class="primary">Применить</button></div></div>`)
  $('#save').onclick=async()=>{
    $('#save').disabled=true
    try {
      await api('settings',patch)
      $('#detail').close()
      await refresh()
      toast('Настройки сохранены')
    } catch(e) {$('#detail').close();error(e.message);window.scrollTo(0,0)}
  }
}

async function boot() {
  const login=new URLSearchParams(location.hash.slice(1)).get('access')
  if(login) history.replaceState(null,'','/')
  const response=await fetch('/session',login?{method:'POST',headers:{'X-Broker-Login':login}}:{})
  const result=await response.json()
  if(!response.ok)throw new Error(reason(result.reason))
  csrf=result.csrf
  $('#filters').elements.state.innerHTML=stateOptions()
  $('#filters').onsubmit=event=>{event.preventDefault();readFilters();refresh()}
  $('#filters').onreset=()=>setTimeout(()=>{for(const el of $$('#filters select'))el.selectedIndex=0;$('#filters').elements.period.value='24';readFilters();refresh()},0)
  $('#close').onclick=()=>$('#detail').close()
  $('#refresh').onclick=()=>{if(page==='history')readFilters();refresh()}
  document.addEventListener('click',event=>{
    const node=event.target.closest('button,tr[data-id],tr[data-lease]')
    if(!node)return
    const d=node.dataset
    if('close' in d)$('#detail').close()
    if(d.id||d.job||d.lease){
      const version=++detailVersion
      const open=d.lease?leaseDetail:detail
      open(d.lease||d.id||d.job,version).catch(e=>{if(version===detailVersion)error(e.message)})
    }
    if(d.history)changeHistory(d.history)
    if(d.tab){detailVersion++;activeTab=d.tab;refresh()}
    if(d.state){$('#filters').elements.state.value=d.state;readFilters();refresh()}
    if(d.add)$('#'+d.add).insertAdjacentHTML('beforeend',editLine(d.add,'',null,poolNames()))
    if('remove' in d){node.closest('.form-line').remove();updatePools()}
  })
  window.addEventListener('hashchange',route)
  window.addEventListener('pagehide',()=>stream?.close())
  window.addEventListener('pageshow',event=>{if(event.persisted&&!stopped){connect();refresh()}})
  setInterval(()=>{
    if(stopped||page!=='overview'||document.hidden)return
    for(const node of $$('#overview [data-since]')){
      const since=Number(node.dataset.since)
      if(since>0)node.textContent=elapsed(Date.now()-since)
    }
  },1000)
  setInterval(()=>{if(page==='overview'&&!document.hidden)refresh()},15000)
  route()
  connect()
}
boot().catch(e=>{error(e.message);live(false);$('#refresh').onclick=()=>location.reload()})
