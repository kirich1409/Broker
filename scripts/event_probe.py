"""One-shot MCP Events interoperability test, not a production MCP endpoint."""
import argparse
import asyncio
import base64
from contextlib import ExitStack
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import subprocess as sp
import sys
import tempfile
import time
import urllib.request
import urllib.error
from agents_live import binary
from agents_steer import server, response, receive, send, isolated_args, now

EVENT = 'job.finished'
MODEL = 'gpt-6.2-sol'
SCRIPT = str(Path(__file__).resolve())
EXT = 'io.modelcontextprotocol/events'
SCHEMA = dict(type='object',properties={})


def serve(root):
    # No arbitrary command inputs. Emit once for the job created by this subscription.
    def emit(**obj):
        print(json.dumps(dict(jsonrpc='2.0',**obj)),flush=True)
    if (root/'matrix').exists():
        from event_matrix import serve_matrix
        emit=serve_matrix(root,emit)
    modern=False
    for line in sys.stdin:
        msg=json.loads(line)
        method=msg.get('method')
        p=msg.get('params') or {}
        with (root/'wire').open('a') as f:
            print(now(),method,file=f)
        if 'id' not in msg:
            continue
        i=msg['id']
        if (root/'matrix').exists() and method in ('events/list','events/stream','tools/list','tools/call'):
            result=emit.handle(i,method,p)
            if result is None:
                continue
        elif method=='server/discover':
            modern=True
            result=dict(supportedVersions=['2026-07-28'],capabilities=dict(tools={},extensions={EXT:dict(listChanged=False)}))
        elif method=='initialize':
            modern=False
            result=dict(protocolVersion=p['protocolVersion'],serverInfo=dict(name='probe',version='0.1'),
                        capabilities=dict(tools={},extensions={EXT:dict(listChanged=False)}))
        elif method=='tools/list':
            result=dict(tools=[dict(name='ping',description='Probe connectivity',inputSchema=SCHEMA)])
        elif method=='tools/call':
            result=dict(content=[dict(type='text',text='OK')])
        elif method=='events/list':
            result=dict(events=[dict(name=EVENT,description='One broker test job completed',delivery=['push'],
                                     inputSchema=SCHEMA,payloadSchema=dict(type='object',properties={
                                         'jobId':dict(type='string'),'state':dict(type='string')}))])
        elif method=='events/stream' and p.get('name')==EVENT:
            meta={'io.modelcontextprotocol/subscriptionId':i}
            emit(method='notifications/events/active',params=dict(_meta=meta,heartbeatMs=30000,truncated=False,cursor='0'))
            flags=['--state-dir',str(root/'state'),'--json']
            job=json.loads(sp.check_output([binary,'submit','build',*flags,'--request-id','probe',
                '--root',root/'work','--','/bin/sleep','7'],stderr=sp.DEVNULL))
            done=json.loads(sp.check_output([binary,'wait',job['job-id'],*flags,'--timeout','8s']))
            assert done['state']=='succeeded'
            data=dict(jobId=done['job-id'],state=done['state'])
            (root/'done').write_text(json.dumps(data))
            with (root/'wire').open('a') as f:
                print(now(),'sent job.finished',file=f)
            emit(method='notifications/events/event',params=dict(_meta=meta,eventId=data['jobId'],name=EVENT,
                 timestamp=datetime.now(timezone.utc).isoformat(timespec='milliseconds').replace('+00:00','Z'),
                 cursor='1',data=data))
            continue
        elif method=='ping':
            result={}
        else:
            emit(id=i,error=dict(code=-32601,message='Unsupported method'))
            continue
        if modern:
            result.update(ttlMs=30000,cacheScope='private',resultType='complete',_meta={'io.modelcontextprotocol/serverInfo':dict(name='broker-probe',version='0.1')})
        emit(id=i,result=result)


def command(root):
    return [sys.executable,SCRIPT,'--serve',str(root)]


async def host_fallback(root,proc,tid):
    async def turn(i,prompt):
        send(proc,i,'turn/start',dict(threadId=tid,input=[dict(type='text',text=prompt)]))
        texts=[]
        while True:
            msg=await receive(proc)
            params=msg.get('params',{})
            if msg.get('method')=='item/completed':
                item=params['item']
                assert item['type'] not in ('commandExecution','mcpToolCall')
                if item['type']=='agentMessage':
                    texts.append(item['text'])
            if msg.get('method')=='turn/completed':
                assert params['turn']['status']=='completed'
                return ' '.join(texts)

    assert 'READY' in await turn(6,'Reply READY only. Do not call tools.')
    print('Codex first turn completed',flush=True)
    stream=await asyncio.create_subprocess_exec(*command(root),stdin=sp.PIPE,stdout=sp.PIPE)
    try:
        for i,method,params in [(1,'server/discover',{}),(2,'events/stream',dict(name=EVENT,arguments={}))]:
            stream.stdin.write(json.dumps(dict(jsonrpc='2.0',id=i,method=method,params=params)).encode()+b'\n')
            reply=json.loads(await stream.stdout.readline())
            if i==1:
                assert EXT in reply['result']['capabilities']['extensions']
            else:
                assert reply['method']=='notifications/events/active'
        event=json.loads(await stream.stdout.readline())
        assert event['method']=='notifications/events/event'
        data=event['params']['data']
        assert data==json.loads((root/'done').read_text())
    finally:
        stream.terminate()
        await stream.wait()
    answer=await turn(7,'No tools. Echo only the jobId and state from '+json.dumps(data))
    assert data['jobId'] in answer and data['state'] in answer
    print(now(),'Codex host turn matched job and state')


async def codex(root,live):
    _,args=isolated_args(root,'work')
    args=args[:args.index(next(s for s in args if s.startswith('hooks.PreToolUse=')))-1]
    cmd=command(root)
    for k,v in dict(command=cmd[0],args=cmd[1:],required=True).items():
        args.extend(['-c','mcp_servers.broker_probe.'+k+'='+json.dumps(v,ensure_ascii=False)])
    async with server(root,'work',args) as proc:
        send(proc,2,'thread/start',dict(cwd=str(root/'work'),ephemeral=True,sandbox='read-only',approvalPolicy='never'))
        tid=(await response(proc,2))['thread']['id']
        send(proc,3,'mcpServerStatus/list',dict(threadId=tid,serverName='broker_probe'))
        await response(proc,3)
        send(proc,4,'mcpServer/event/stream/start',dict(threadId=tid,subscriptionId='trial',
             server='broker_probe',name=EVENT,arguments={}))
        deadline=time.monotonic()+12
        events=[]
        while time.monotonic()<deadline:
            try: msg=await asyncio.wait_for(receive(proc),.5)
            except asyncio.TimeoutError:continue
            except RuntimeError as err:
                if 'MCP event subscriptions are only supported for hosted apps' not in str(err):
                    raise
                print('Codex local subscription rejected',err,flush=True)
                if live:
                    await host_fallback(root,proc,tid)
                return
            if msg.get('method')=='turn/started':
                events.append('turn')
            if msg.get('method')=='mcpServer/event/stream/notification':
                v=msg['params']['notification']
                print('codex',v['method'],flush=True)
                events.append(v['method'])
                if v['method']=='notifications/events/event':
                    assert v['params']['data']==json.loads((root/'done').read_text())
                    deadline=time.monotonic()+3
        print('codex events',events,flush=True)
        if 'notifications/events/event' not in events:raise RuntimeError('no event')
        send(proc,5,'mcpServer/event/stream/stop',dict(subscriptionId='trial'))
        await response(proc,5)


def opencode(root,live,trial=None,*,server_command=None):
    config=root/'profile/opencode'
    config.mkdir(parents=True)
    settings={'model':'openai/'+MODEL,'small_model':'openai/'+MODEL,'automations':True,
              'mcp':{'servers':{'broker_probe':{'type':'local','command':server_command or command(root),'codemode':False}}}}
    (config/'opencode.json').write_text(json.dumps(settings))
    env={k:os.environ[k] for k in ('HOME','PATH','TMPDIR','LANG') if k in os.environ}
    env['XDG_CONFIG_HOME']=str(config.parent)
    if not live:
        env['XDG_DATA_HOME']=str(root/'data')
    with ExitStack() as processes:
        proc=url=headers=sid=None
        def start():
            nonlocal proc,url,headers
            proc=processes.enter_context(sp.Popen(
                ['opencode','serve','--hostname','127.0.0.1','--port','0'],cwd=root/'work',env=env,
                stdout=sp.PIPE,stderr=sp.STDOUT,text=True))
            processes.callback(proc.terminate)
            url=proc.stdout.readline().strip().split()[-1]
            password=proc.stdout.readline().strip().split()[-1]
            assert url.startswith('http://127.0.0.1:')
            headers={'Authorization':'Basic '+base64.b64encode(('opencode:'+password).encode()).decode(),
                     'Content-Type':'application/json'}
        start()
        try:
            def api(path,body=None,method=None):
                req=urllib.request.Request(url+'/api/'+path,data=None if body is None else json.dumps(body).encode(),
                                            headers=headers,method=method)
                try:
                    with urllib.request.urlopen(req,timeout=10) as res:
                        data=res.read()
                except urllib.error.HTTPError as ex:
                    print(ex.code,ex.read()[:350])
                    raise
                if data:
                    obj=json.loads(data)
                    return obj.get('data',obj) if isinstance(obj,dict) else obj
            session=api('session',dict(title='Broker event test',model=dict(id=MODEL,providerID='openai'),
                                 permissions=[dict(action=key,resource='*',effect='deny')
                                   for key in ('shell','bash','edit','external_directory','webfetch','task')]))
            sid='session/'+session['id']
            for _ in range(20):
                if any(x['name']=='broker_probe' and x['status']['status']=='connected' for x in api('mcp')):break
                time.sleep(.25)
            else:raise RuntimeError(str(api('mcp'))[:550])
            if live:
                assert [c.get('method') for x in api('integration') if x['id']=='openai' for c in x['connections']]==['oauth']
            if not live:
                print("OpenCode discovery OK")
                return
            if trial:
                def restart():
                    proc.terminate()
                    proc.wait(timeout=10)
                    start()
                    api.pid=proc.pid
                api.restart=restart
                api.pid=proc.pid
                return trial(root,api,session)
            prompt=("Local integration test. Use list_mcp_events on broker_probe and automation_create "
                    "to subscribe this same session to the push event job.finished with args {}. "
                    "Create exactly one event trigger with expiry in 2 minutes and a prompt action "
                    "to this session: 'Reply with the exact jobId and state from this event. No tools.' "
                    "No shell or code actions. Finish immediately after creation with READY. "
                    "Do not poll or wait. If unavailable, explain the error.")
            api(sid+'/prompt',dict(text=prompt))
            seen=set()
            idle=False
            for _ in range(160):
                entries=api('experimental/automation?sessionID='+session['id'])
                if entries and not idle and api(sid).get('outcome')=='succeeded' and not (root/'done').exists():
                    idle=True
                    print(now(),'OpenCode idle before event',flush=True)
                for perm in api(sid+'/permission'):
                    print('permission',perm['action'],flush=True)
                    raise RuntimeError('pending approval')
                messages=api(sid+'/message')
                for m in messages:
                    if m['type']!='assistant':continue
                    for part in m['content']:
                        if part['type']=='tool':
                            key=(part['id'],part['state']['status'])
                            if key not in seen:
                                seen.add(key)
                                print('tool',part['name'],key[1],str(part['state'].get('error',''))[:180],flush=True)
                        if part['type']=='text' and (root/'done').exists():
                            data=json.loads((root/'done').read_text())
                            if data['jobId'] in part['text'] and data['state'] in part['text']:
                                print(now(),'OpenCode agent matched job and state, idle before event:',idle,flush=True)
                                assert idle
                                return
                if api(sid).get('outcome') and not entries:
                    print([c['text'][:250] for m in messages if m['type']=='assistant' for c in m['content'] if c['type']=='text'][:2])
                    break
                time.sleep(.4)
            raise RuntimeError('no matching assistant reply')
        finally:
            try:
                if live and sid:
                    for entry in api('experimental/automation?sessionID='+session['id']):
                        api('experimental/automation/'+entry['id'],method='DELETE')
                    assert not api('experimental/automation?sessionID='+session['id'])
                    print('subscriptions cleaned')
                if sid:api(sid,method='DELETE')
            finally:proc.terminate()


def test(client,live):
    with tempfile.TemporaryDirectory(dir='/tmp',prefix='rb-event-') as td:
        root=Path(td).resolve()
        (root/'work').mkdir()
        (root/'state').mkdir(mode=0o700)
        with sp.Popen([binary,'serve','--state-dir',root/'state']) as broker:
            try:
                for _ in range(100):
                    if (root/'state/broker.sock').exists():break
                    time.sleep(.05)
                if client=='codex':asyncio.run(asyncio.wait_for(codex(root,live),90))
                else:opencode(root,live)
            finally:
                broker.terminate()
                if (root/'wire').exists():print((root/'wire').read_text()[-700:])


if __name__=='__main__':
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--serve',type=Path)
    parser.add_argument('--live',action='store_true')
    parser.add_argument('--client',choices=['codex','opencode'])
    args=parser.parse_args()
    if args.serve:serve(args.serve)
    elif args.client:test(args.client,args.live)
    else:parser.error('choose --client')
