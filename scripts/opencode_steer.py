"""One-slot OpenCode v2 comparison. Use the existing OpenAI OAuth connection only."""
import argparse
import base64
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import subprocess as sp
import sys
import sqlite3
import re
import tempfile
import threading
import time
import urllib.request

import agents_live as live
from agents_steer import now, relay

MODEL = 'gpt-6.2-sol'


class Adaptive:
    """Test-only OpenCode relay. One independent build per session."""
    steps = (8000, 15000, 30000, 45000)
    description = ('Wait for a job-id with timeout-ms=45000 as the maximum. The client '
                   'uses 8000, 15000, 30000, then 45000 ms, resetting after new user input. '
                   'For acquire-id use 1..8000. A timeout does not cancel the request.')

    def __init__(self, tmp, name):
        self.marker = tmp/(name+'.reset')
        self.requests = tmp/(name+'.requested')
        self.index = 0

    def apply(self, args):
        if self.marker.exists():
            self.marker.unlink()
            self.index = 0
        requested = args['timeout-ms']
        args['timeout-ms'] = min(requested, self.steps[self.index])
        self.index = min(self.index+1, len(self.steps)-1)
        with self.requests.open('a') as log:
            print(requested, file=log)


def configure(tmp, name, wait_ms):
    home = tmp/('config-'+name)
    config = home/'opencode'
    config.mkdir(parents=True)
    (config/'plugins').mkdir()
    guard = config/'plugins/guard.ts'
    command = [sys.executable,'-I',str(live.base/'examples/codex-hooks/gradle_guard.py'),'--audit',str(tmp/(name+'.audit'))]
    guard.write_text('''import {execFileSync} from "node:child_process"
export default {id:"broker-guard",async setup(ctx){
 await ctx.tool.hook("execute.before", e=>{
  if (!["bash","shell"].includes(e.tool)) return
  const [cmd,...args]=COMMAND
  const input=JSON.stringify({hook_event_name:"PreToolUse",tool_name:"Bash",tool_input:e.input})
  const result=execFileSync(cmd,args,{input,encoding:"utf8",timeout:3000})
  if(result) throw Error(JSON.parse(result).hookSpecificOutput.permissionDecisionReason)
 })
}}
'''.replace('COMMAND',json.dumps(command)))
    relay = [sys.executable,str(live.base/'scripts/agents_steer.py'),'--relay',str(tmp),name]
    if wait_ms == 8000:
        skill = tmp/name/'.agents/skills/resource-broker/SKILL.md'
        skill.write_text(skill.read_text().replace('45000','8000'))
        relay = [sys.executable,str(Path(__file__).resolve()),'--short-relay',str(tmp),name]
    elif wait_ms == 'adaptive':
        skill = tmp/name/'.agents/skills/resource-broker/SKILL.md'
        skill.write_text(skill.read_text().replace('Для долгой сборки', 'Клиент сам ограничивает ожидание команды последовательностью 8, 15, 30, 45 секунд и сбрасывает её после нового сообщения. Для долгой сборки'))
        relay = [sys.executable,str(Path(__file__).resolve()),'--adaptive-relay',str(tmp),name]
    settings = {'model':'openai/'+MODEL,'small_model':'openai/'+MODEL,
                'mcp':{'servers':{'resource_broker':{'type':'local','command':relay,
                        'codemode':False,'timeout':{'execution':90000}}}}}
    (config/'opencode.json').write_text(json.dumps(settings))
    env = {k:os.environ[k] for k in ('HOME','PATH','TMPDIR','JAVA_HOME','LANG') if k in os.environ}
    return dict(env,XDG_CONFIG_HOME=str(home))


def run_one(tmp, name, barrier, probe, wait_ms):
    work = tmp/name
    env = configure(tmp,name,wait_ms)
    with sp.Popen(['opencode','serve','--hostname','127.0.0.1','--port','0'],cwd=work,env=env,
                  stdout=sp.PIPE,stderr=sp.STDOUT,text=True) as proc:
        sid = None
        try:
            url = proc.stdout.readline().strip().split()[-1]
            password = proc.stdout.readline().strip().split()[-1]
            if not url.startswith('http://127.0.0.1:'):
                raise RuntimeError('unexpected OpenCode startup')
            headers = {'Authorization':'Basic '+base64.b64encode(('opencode:'+password).encode()).decode(),
                       'Content-Type':'application/json'}
            def api(path, body=None, method=None):
                req = urllib.request.Request(url+'/api/'+path,data=None if body is None else json.dumps(body).encode(),
                                             headers=headers,method=method)
                with urllib.request.urlopen(req,timeout=12) as res:
                    data=res.read()
                    if not data:return None
                    v=json.loads(data)
                    return v.get('data',v) if isinstance(v,dict) else v
            session=api('session',dict(title='Broker trial '+name,model=dict(id=MODEL,providerID='openai')))
            sid='session/'+session['id']
            for _ in range(60):
                if any(x['name']=='resource_broker' and x['status']['status']=='connected' for x in api('mcp')):
                    break
                time.sleep(.25)
            else:raise RuntimeError('MCP unavailable')
            methods=[c.get('method') for x in api('integration') if x['id']=='openai' for c in x['connections']]
            if methods!=['oauth'] or session['model']['providerID']!='openai' or session['model']['id']!=MODEL:
                raise RuntimeError('requires OpenAI OAuth')
            time.sleep(2)
            plugins=api('plugin')
            if not any(x['id']=='broker-guard' and x['state']['status']=='active' for x in plugins):
                print([(x['id'],str(x['state'])[:220]) for x in plugins if x['source']['type']!='builtin' or 'guard' in x['id']])
                raise RuntimeError('guard unavailable')
            print(name,'ready',flush=True)
            if probe:return
            barrier.wait(timeout=45)
            trial(tmp,name,api,sid,wait_ms)
        finally:
            try:
                if sid:api(sid,method='DELETE')
            finally:
                proc.terminate()


def trial(tmp,name,api,sid,wait_ms):
    work=tmp/name
    trace=tmp/(name+'.events')
    wire=tmp/(name+'.wire')
    stamps={file: (work/'qa'/file).stat().st_mtime_ns if (work/'qa'/file).exists() else None for file in live.qa_files}
    def event(action,**values):
        with trace.open('a') as f:
            print(json.dumps(dict(ms=now(),action=action,**values)),file=f)
    api(sid+'/prompt',dict(text=live.build_prompt(live.tasks[name][0])))
    event('first_prompt')
    sent=delivered=False
    stage=None
    limit=time.monotonic()+540
    while time.monotonic()<limit:
        for file in stamps:
            path=work/'qa'/file
            if path.exists() and path.stat().st_mtime_ns!=stamps[file]:
                stamps[file]=path.stat().st_mtime_ns
                event('write',file=file,mtime=stamps[file]//1000000)
        if not sent and wire.exists():
            lines=wire.read_text().splitlines()
            if lines and stage is None:
                stage=1
                if wait_ms == 'adaptive':
                    db=sqlite3.connect((tmp/'state/broker.sqlite').as_uri()+'?mode=ro',uri=True)
                    try:
                        stage=db.execute("select sequence from jobs where root_path=?",(str(work),)).fetchone()[0]
                    finally:
                        db.close()
                    event('stage',position=stage)
            if lines and len(lines)>=2*stage-1 and now()-int(lines[2*stage-2].split()[0])>=5000:
                expected=Adaptive.steps[stage-1] if wait_ms=='adaptive' else wait_ms
                if len(lines)!=2*stage-1 or lines[-1].split()[1]!='sent' or int(lines[-1].split()[3])>expected:
                    raise RuntimeError(f'no active {wait_ms}ms wait')
                event('steer_sent')
                second=api(sid+'/prompt',dict(text=live.qa_prompt.strip(),delivery='steer'))
                event('steer_ack',delivery=second['delivery'])
                if wait_ms=='adaptive':
                    (tmp/(name+'.reset')).touch()
                sent=True
        if sent and not delivered and not any(m['id']==second['id'] for m in api(sid+'/inbox')):
            delivered=True
            event('out_of_inbox')
        info=api(sid)
        if info.get('outcome') and info['time'].get('idle',0)>=info['time'].get('busy',0):
            event('finish',outcome=info['outcome'])
            break
        for request in api(sid+'/permission'):
            print(name,'pending',request['action'],flush=True)
            raise RuntimeError('pending permission')
        time.sleep(.15)
    else:raise TimeoutError(name)
    messages=api(sid+'/message?limit=100')
    for m in messages:
        if m['type']=='assistant':
            for part in m['content']:
                if part['type']=='tool':
                    body=json.dumps(part['state'].get('content',[]))
                    inp=json.dumps(part['state'].get('input',{}))
                    event('tool',name=part['name'],time=part['time'],status=part['state']['status'],
                          qa=any(k in inp for k in ('qa/','summarize','unittest')),
                          skill='resource-broker' in inp and ('SKILL.md' in inp or part['name']=='skill'),
                          tests=re.findall(r'Ran (\d+) tests? in ',body))
            if m.get('error'): print(name,'model error',str(m['error'])[:160],flush=True)
    print(name,info['outcome'],flush=True)


def main(tmp,probe,wait_ms):
    broker=live.setup_trial(tmp,True,True,{})
    names=['csv'] if probe else list(live.tasks)
    try:
        barrier=threading.Barrier(len(names))
        with ThreadPoolExecutor(len(names)) as pool:
            jobs=[pool.submit(run_one,tmp,name,barrier,probe,wait_ms) for name in names]
            for j in jobs:j.result()
    finally:
        broker.terminate()
        broker.wait(timeout=15)
    if not probe:
        db=sqlite3.connect(tmp/'state/broker.sqlite')
        results={}
        for n,(_,pairs,hidden) in live.tasks.items():
            w=tmp/n
            (tmp/'Hidden.java').write_text(live.checks('Hidden',pairs+hidden))
            jar=w/'build/libs'/f'{n}.jar'
            passed=jar.exists() and sp.run(['java','--class-path',jar,tmp/'Hidden.java'],cwd=tmp,timeout=20).returncode==0
            def lines(path):
                return path.read_text().splitlines() if path.exists() else []
            expected=dict(total=5,failed=[n+'.'+k for k in ('alpha','beta','zero')])
            audit=lines(tmp/(n+'.audit'))
            results[n]=dict(events=list(map(json.loads,lines(tmp/(n+'.events')))),wire=lines(tmp/(n+'.wire')),
                requested=list(map(int,lines(tmp/(n+'.requested')))),
                hook_checks=len(audit),denied=sum(x.endswith(' deny') for x in audit),
                wrapper=lines(w/'wrapper-starts'),gradle=lines(w/'invocations'),jar_tests=passed,
                qa=(w/'qa/summary.json').exists() and json.loads((w/'qa/summary.json').read_text())==expected,
                jobs=db.execute("select state,accepted_at_ms,started_at_ms,finished_at_ms from jobs where root_path=?",(str(w),)).fetchall())
        db.close()
        print(json.dumps(results),flush=True)


if __name__=='__main__':
    parser=argparse.ArgumentParser(description=__doc__)
    mode=parser.add_mutually_exclusive_group(required=True)
    mode.add_argument('--probe',action='store_true')
    mode.add_argument('--live',action='store_true')
    mode.add_argument('--short-relay',nargs=2,help=argparse.SUPPRESS)
    mode.add_argument('--adaptive-relay',nargs=2,help=argparse.SUPPRESS)
    parser.add_argument('--wait-ms',choices=['8000','45000','adaptive'],default='45000')
    args=parser.parse_args()
    if args.adaptive_relay:
        root,name=args.adaptive_relay
        relay(Path(root),name,adaptive=Adaptive(Path(root),name))
        sys.exit()
    if args.short_relay:
        relay(Path(args.short_relay[0]),args.short_relay[1],short_wait=True)
        sys.exit()
    with tempfile.TemporaryDirectory(dir='/tmp',prefix='rb-oc-') as td:
        print(Path(td).resolve(),flush=True)
        main(Path(td).resolve(),args.probe,args.wait_ms if args.wait_ms=='adaptive' else int(args.wait_ms))
