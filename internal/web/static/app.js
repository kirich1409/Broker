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
  preparing:'Подготовка', granted:'Выдано', releasing:'Очистка', quarantined:'Изолировано'
}
const reasons = {
  workspace_busy:'Рабочий каталог занят', pool_full:'Все слоты пула заняты',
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
function badge(state) {
  const tone = ['succeeded','free','granted'].includes(state) ? 'good' :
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
    throw new Error(msg)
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
    $('#stamp').textContent='Обновлено в '+clock(Date.now())
    live(true)
  } catch(e) {if(now===epoch){error(e.message);live(false)}}
  finally {
    $('#refresh').disabled=stopped
    refreshing=false
    if(dirty){dirty=false;schedule()}
  }
}
function route() {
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
  return `<div class="scroller"><table class="${compact?'compact':''}">
    <thead><tr><th>Задача</th><th>Статус</th><th class="optional">Класс</th>
    ${compact?'':'<th>Пул</th><th>Принята</th><th>Ожидание</th>'}
    <th>${compact?'Время':'Выполнение'}</th>${compact?'':'<th>Пик RSS</th>'}<th class="optional"></th></tr></thead>
    <tbody>${jobs.map(j=>{
      const wait=j['wait-ms']??(Date.now()-j['accepted-at-ms'])
      const duration=j['duration-ms']??(j['started-at-ms']&&!j['finished-at-ms']?Date.now()-j['started-at-ms']:null)
      const since=compact&&!j['finished-at-ms']?(j['started-at-ms']||j['accepted-at-ms']):0
      const details=j['cleanup-pending']?'Ресурс заблокирован':reason(j.reason)
      return `<tr data-id="${esc(j['job-id'])}"><td><button class="name plain" data-job="${esc(j['job-id'])}">${esc(j['task-id']||j.tool)}</button>
        <small class="mono">${esc(j['job-id'].slice(0,12))}</small></td>
        <td>${badge(j.state)}${details?`<small>${esc(details)}</small>`:''}</td>
        <td class="optional"><span class="tag">${esc(j.workload)}</span></td>
        ${compact?'':`<td>${esc(j.pool)}</td><td>${stamp(j['accepted-at-ms'])}</td><td>${elapsed(wait)}</td>`}
        <td data-since="${since}">${elapsed(compact&&j.state==='queued'?wait:duration)}</td>
        ${compact?'':`<td>${size(j['peak-rss-bytes'])}</td>`}<td class="optional">${icon('right')}</td></tr>`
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

function providers(s) {
  const resources=s.resources.map(r=>`<div class="resource">${symbol(r.type==='camera'?'camera':r.type?'phone':'link')}
    <div><div class="name">${esc(r.provider)}</div>
    <div class="sub">${[r.type,...(r.tags||[])].filter(Boolean).map(esc).join(' · ')||'Провайдер'}</div></div>${badge(r.state)}</div>`)
  const requests=s.requests.map(r=>`<div class="resource">
    ${symbol('clock')}<div><div class="name">${esc(r['task-id']||r['acquire-id'].slice(0,12))}</div>
    <div class="sub">${r['in-use']?'Используется командой':r['expires-at']&&r.state==='granted'?'До '+clock(r['expires-at']):r['confirm-by']?'Подтвердить до '+clock(r['confirm-by']):esc(reason(r.reason))}</div></div>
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
    <div class="stack">${poolCard(v)}${providers(v.leases)}
      <div class="between muted"><span>Брокер работает</span><span>${elapsed(v['uptime-ms'])}</span></div>
    </div></div></div>`
  }
}

let cursor=0,previous=[],filter={}
function readFilters(){
  const q=Object.fromEntries(new FormData($('#filters')))
  const to=Date.now()+1
  filter={...q,from:to-Number(q.period)*3600000,to}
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
  const [v,m,p]=await Promise.all([api('settings'),api('metrics?'+q),api('jobs?'+q+'&before='+cursor)])
  const metrics=metric('Запуски','activity','',m.runs)+metric('Среднее ожидание','queue','amber',elapsed(m['mean-wait-ms']))+
    metric('Среднее выполнение','clock','blue',elapsed(m['mean-duration-ms']))+
    metric('Пик RSS','chip','purple',size(m['max-rss-bytes']))
  const outcomes=Object.entries(m.states).sort((a,b)=>b[1]-a[1]).map(([state,n])=>
    `<button type="button" class="outcome" data-state="${esc(state)}">${badge(state)}<b>${num(n)}</b></button>`).join('')
  const status=card('По статусу',`<div class="card-body outcomes">
    ${outcomes||'<p class="muted">Нет данных за выбранный период</p>'}</div>
    <div class="footer">RSS измерен у ${m.measured} из ${m.runs} запусков. Учитывается основной процесс.</div>`)
  const pager=`<div class="pagination"><button type="button" id="prev" ${previous.length?'':'disabled'}>Назад</button>
    <span>Страница ${previous.length+1} · Всего ${num(m.total)}</span>
    <button type="button" id="next" ${p.next?'':'disabled'}>Далее</button></div>`
  return ()=>{
    for(const [key,field,hint] of [['workload','workloads','Все классы'],['pool','pools','Все пулы']]){
      const el=$('#filters').elements[key]
      const historical=p.jobs.map(j=>j[key])
      el.innerHTML=options([...Object.keys(v.config[field]),...historical],el.value||filter[key],hint)
    }
    $('#report').innerHTML=`<div class="stack"><div class="stats">${metrics}</div>
      <div class="columns">${chart(m,false)}${status}</div>
      ${card('История задач',jobTable(p.jobs)+pager)}</div>`
    $('#prev').onclick=()=>{cursor=previous.pop()||0;refresh()}
    $('#next').onclick=()=>{previous.push(cursor);cursor=p.next;refresh()}
  }
}

function showDialog(title,html) {
  $('#dialog-title').textContent=title
  $('#content').innerHTML=html
  $('#detail').showModal()
}
const list = fields => `<dl>${fields.map(([name,value])=>`<dt>${esc(name)}</dt><dd>${value}</dd>`).join('')}</dl>`
async function detail(id) {
  const j=await api('jobs/'+encodeURIComponent(id))
  const memory=j['group-memory']
  const fields=[
    ['Идентификатор',`<code>${esc(id)}</code>`],['Общая задача',esc(j['task-id']||'—')],
    ['Статус',badge(j.state)],['Причина',esc(reason(j.reason)||'—')],['Команда',esc(j.tool)],
    ['Класс и пул',esc(j.workload+' · '+j.pool)],['Принята',stamp(j['accepted-at-ms'])],
    ['Начало',stamp(j['started-at-ms'])],['Завершение',stamp(j['finished-at-ms'])],
    ['Ожидание',elapsed(j['wait-ms']??Date.now()-j['accepted-at-ms'])],
    ['Выполнение',elapsed(j['duration-ms'])],['Пик RSS процесса',size(j['peak-rss-bytes'])],
    ['Тип запуска',j.temperature==='hot'?'Тёплый':j.temperature==='cold'?'Холодный':'Неизвестен'],
    ['Код завершения',j['exit-code']??'—'],['Сигнал',j.signal??'—'],
    ['Очистка ожидается',j['cleanup-pending']?'Да':'Нет']
  ]
  if(memory) {
    const coverage=memory.quality==='sampled'?'По выборке':memory.quality==='partial'?'Неполные данные':'Нет данных'
    fields.push(
      ['Пик памяти группы',size(memory['peak-footprint-bytes'])],
      ['Покрытие',coverage],
      ['Замеры',`Учтено ${num(memory.samples)}, пропущено ${num(memory.missed)}`]
    )
    if(memory.samples) fields.push(['Процессов на пике',num(memory['processes-at-peak'])])
    fields.push(['Общие процессы',memory['shared-attribution']==='ambiguous'?'Связь неоднозначна':'Связь неизвестна'])
    if(memory['unattributed-peak-bytes']!=null) fields.push(
      ['Отдельный пик вне расчёта',`${size(memory['unattributed-peak-bytes'])} · процессов ${num(memory['unattributed-processes-at-peak'])}`]
    )
  }
  showDialog('Сведения о задаче',`<div class="stack">${list(fields)}
    <div class="between"><button id="copy">${icon('copy')} Скопировать ID</button>
    <button class="primary" data-close>Закрыть</button></div></div>`)
  $('#copy').onclick=async()=>{await navigator.clipboard.writeText(id);$('#copy').textContent='ID скопирован'}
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
        ${timeouts}</div><div class="stack">${leases}${storage}
        ${card('Правила допуска',`<div class="card-body stack">${list([
          ['Политика','По числу слотов'],['Очередь','BestEffortFIFO'],['Лимит очереди',c.admission['queue-limit']+' '+noun(c.admission['queue-limit'],'заявка','заявки','заявок')]
        ])}<p class="muted">Команды провайдеров и лимит очереди меняются в <code>broker.toml</code>.</p></div>`)}
      </div></div>
      <div class="form-actions"><p class="muted">Текущие задачи продолжают работу. Изменения затронут следующие допуски и новые запросы.</p>
        <button type="button" id="undo">Сбросить</button><button type="submit" class="primary">Проверить изменения</button></div></form>`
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
  const v=await api('settings',{...patch,preview:true})
  const changes=[]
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
    const node=event.target.closest('button,tr[data-id]')
    if(!node)return
    const d=node.dataset
    if('close' in d)$('#detail').close()
    if(d.id||d.job)detail(d.id||d.job).catch(e=>error(e.message))
    if(d.tab){activeTab=d.tab;refresh()}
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
