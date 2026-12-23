"""Opt-in OpenCode test with four scoped subscriptions to one stdio adapter."""
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from datetime import datetime, timezone
import argparse
import json
from pathlib import Path
import subprocess as sp
import tempfile
import threading
import time

from event_probe import EVENT, MODEL, SCHEMA, binary, now, opencode

CHANNELS = 'ABCD'


def record(root, action, channel):
    with (root/'trace').open('a') as log:
        print(now(), action, channel, file=log)


def serve_matrix(root, output):
    lock = threading.Lock()
    def emit(**obj):
        with lock:
            output(**obj)

    series=(root/'series').exists()

    def push(i, ch, args):
        meta = {'io.modelcontextprotocol/subscriptionId': i}
        emit(method='notifications/events/active', params=dict(
            _meta=meta, heartbeatMs=240000, truncated=False, cursor='0'))
        record(root, 'active', ch)
        if series:
            from event_series import stream
            record(root,'cursor',str(args.get('cursor','missing')))
            return stream(root, ch, emit, meta,args.get('cursor'))
        path = root/ch
        while not path.exists():
            time.sleep(.05)
        data = json.loads(path.read_text())
        for seq in range(2 if ch == 'D' else 1):
            if seq:
                time.sleep(2)
            record(root, 'sent', ch)
            emit(method='notifications/events/event', params=dict(
                _meta=meta, eventId=data['jobId'], name=EVENT, cursor='1', data=data,
                timestamp=datetime.now(timezone.utc).isoformat(timespec='milliseconds').replace('+00:00','Z')))

    def review(i,ch):
        record(root, 'review-start', ch)
        time.sleep(15)
        record(root, 'review-end', ch)
        emit(id=i, result=dict(content=[dict(type='text', text='6 passed, 2 failed. Code Q72.')],
                               ttlMs=0, cacheScope='private', resultType='complete'))

    def handle(i, method, params):
        schema = dict(type='object', required=['channel'],
                      properties=dict(channel=dict(type='string', enum=list(CHANNELS))))
        if method == 'events/list':
            return dict(events=[dict(name=EVENT, description='One job on your channel', delivery=['push'],
                        inputSchema=schema, payloadSchema=dict(type='object', properties={
                        'jobId':dict(type='string'), 'state':dict(type='string')}))])
        if (root/'wait-mode').exists():
            if method=='tools/list':
                return dict(tools=[dict(name='wait',description='Wait up to 8 seconds for the test job',inputSchema=SCHEMA)])
            if method=='tools/call' and params.get('name')=='wait':
                record(root,'wait','A')
                result=cli(root,'wait',(root/'job').read_text(),'--timeout','8s')
                return dict(content=[dict(type='text',text=json.dumps(dict(jobId=result['job-id'],state=result['state'])))])
        if method == 'tools/list':
            return dict(tools=[dict(name='review', description='Read the independent QA report', inputSchema=schema if series else SCHEMA)])
        if method == 'tools/call' and params.get('name') == 'review':
            threading.Thread(target=review, args=(i,params.get('arguments',{}).get('channel','B')), daemon=True).start()
        elif method == 'events/stream' and params.get('name') == EVENT and params.get('arguments',{}).get('channel') in list(CHANNELS):
            threading.Thread(target=push, args=(i,params['arguments']['channel'],params), daemon=True).start()
        else:
            emit(id=i,error=dict(code=-32602,message='Expected channel A, B, C or D'))
    emit.handle = handle
    return emit


def cli(root, action, key, *args):
    out = sp.run([binary,action,key,'--state-dir',root/'state','--json',*args],
                 capture_output=True, timeout=55)
    if not out.stdout:
        raise RuntimeError(out.stderr[:250])
    return json.loads(out.stdout)


def trace(root):
    if not (root/'trace').exists():
        return []
    return [line.split() for line in (root/'trace').read_text().splitlines() if len(line.split())==3]


def trial(root, api, first, seconds, experiment=None):
    with ExitStack() as stack:
        sessions = {'A':first['id']}
        def cleanup(sid):
            path = 'experimental/automation?sessionID='+sid
            for entry in api(path):
                api('experimental/automation/'+entry['id'],method='DELETE')
            assert not api(path)
            api('session/'+sid,method='DELETE')

        for ch in 'BCD':
            session = api('session',dict(title='Event trial '+ch, model=dict(id=MODEL,providerID='openai'),
                          permissions=[dict(action=key,resource='*',effect='deny')
                          for key in ('shell','bash','edit','external_directory','webfetch','task')]))
            sessions[ch] = session['id']
            stack.callback(cleanup,session['id'])

        def prompt(ch, text):
            api('session/'+sessions[ch]+'/prompt',dict(text=text))

        def messages(ch):
            return [p['text'] for m in api('session/'+sessions[ch]+'/message') if m['type']=='assistant'
                    for p in m['content'] if p['type']=='text']

        for ch in CHANNELS:
            action='Reply with exact jobId and state from this event only. No tools.'
            if (root/'paired').exists() and ch in 'CD':
                action='Report exact jobId and state. Also answer every unfinished user request in this turn, including any tool result. No more tools.'
            prompt(ch, 'Local test. Use list_mcp_events on broker_probe and automation_create to subscribe '
                   'this same session to job.finished with arguments {"channel":"'+ch+'"}. '
                   'Create exactly one event automation expiring in 5 minutes with a prompt action in this session: '
                   f'"{action}" '
                   'No code or shell actions. Do not poll. Finish now with READY after successful creation.')
        deadline = time.monotonic()+70
        while time.monotonic()<deadline:
            active = sorted(c for _,a,c in trace(root) if a=='active')
            if active==list(CHANNELS) and all(api('session/'+sid).get('outcome')=='succeeded' for sid in sessions.values()):
                break
            time.sleep(.5)
        else:
            for ch in CHANNELS:
                print(ch,[m[:160] for m in messages(ch)])
            raise RuntimeError('missing or duplicate watches '+str(active))
        print(now(),'four subscriptions ready',flush=True)
        if experiment:
            return experiment(root,api,sessions,prompt)
        jobs = {}
        for ch in CHANNELS:
            folder=root/('work'+ch)
            folder.mkdir()
            job=cli(root,'submit','build','--request-id','trial-'+ch,'--root',folder,
                    '--','/bin/sh','-c',f'sleep {seconds}; exit '+('3' if ch=='C' else '0'))
            jobs[ch]=job['job-id']
            if ch!='A':
                assert job.get('reason')=='pool_full',job
        print(now(),'one slot, three queued',flush=True)
        previous=0
        observed={}
        states={}
        with ThreadPoolExecutor(4) as pool:
            def finish(ch):
                for _ in range(5):
                    result=cli(root,'wait',jobs[ch],'--timeout','40s')
                    if result.get('finished-at-ms'):
                        return result
                raise RuntimeError('job timeout '+ch)
            futures={ch:pool.submit(finish,ch) for ch in CHANNELS}
            review=False
            deadline=time.monotonic()+4*seconds+32
            while time.monotonic()<deadline:
                for ch in CHANNELS:
                    if ch not in states and futures[ch].done():
                        job=futures[ch].result()
                        assert job['started-at-ms']>=previous and job['job-id']==jobs[ch]
                        previous=job['finished-at-ms']
                        states[ch]=job['state']
                        tmp=root/'payload'
                        tmp.write_text(json.dumps(dict(jobId=jobs[ch],state=states[ch])))
                        tmp.replace(root/ch)
                        print(now(),ch,states[ch],job['wait-ms'],job['duration-ms'],flush=True)
                        if ch=='A':
                            review_at=time.monotonic()+seconds-8
                if 'A' in states and not review and time.monotonic()>=review_at:
                    prompt('B','Independent QA task. Call broker_probe review once and report its code and failure percentage. No other tools.')
                    review=True
                for ch,state in states.items():
                    if ch not in observed and any(jobs[ch] in t and state in t for t in messages(ch)):
                        observed[ch]=now()
                        print(now(),ch,'matched',flush=True)
                if len(observed)==4 and now()-observed['D']>12000:
                    break
                time.sleep(.4)
        logs=trace(root)
        texts={ch:messages(ch) for ch in CHANNELS}
        def times(action,ch):
            return [int(t) for t,a,c in logs if a==action and c==ch]
        for ch in CHANNELS:
            print(ch,'response ms', observed[ch]-times('sent',ch)[0] if ch in observed else None,
                  'matching replies',sum(jobs[ch] in t for t in texts[ch]))
        counts={}
        for ch,sid in sessions.items():
            entries=api('experimental/automation?sessionID='+sid)
            counts[ch]=[entry.get('runCount') for entry in entries]
            print(ch,'automation runs',counts[ch],'outcomes',[entry.get('lastOutcome') for entry in entries],
                  'inbox',len(api('session/'+sid+'/inbox')))
            if ch not in observed or ch=='B':
                print(ch,'assistant texts',[t[:200] for t in texts[ch]])
        checks=dict(once=all(v==[1] for v in counts.values()),outcomes=states==dict(A='succeeded',B='succeeded',C='failed',D='succeeded'),
                    matched=len(observed)==4, isolated=all(jobs[c] not in t for ch in CHANNELS
                    for c in CHANNELS if c!=ch for t in texts[ch]),
                    overlap=any(s<times('sent','B')[0]<e for s in times('review-start','B') for e in times('review-end','B')),
                    qa=any('Q72' in t and '25%' in t for t in texts['B']),
                    duplicate=len(times('sent','D'))==2 and sum(jobs['D'] in t for t in texts['D'])==1)
        print(checks,flush=True)
        if 'B' not in observed:
            result=cli(root,'status',jobs['B'])
            assert result['job-id']==jobs['B'] and result['state']==states['B']
            print('B recovered by one host status lookup',flush=True)
        if not all(checks.values()):
            raise RuntimeError('matrix checks failed')


def run(seconds):
    with tempfile.TemporaryDirectory(dir='/tmp',prefix='rb-matrix-') as td:
        root=Path(td).resolve()
        (root/'work').mkdir()
        (root/'state').mkdir(mode=0o700)
        (root/'matrix').touch()
        with sp.Popen([binary,'serve','--state-dir',root/'state']) as broker:
            try:
                opencode(root,True,lambda *args:trial(*args,seconds))
            finally:
                broker.terminate()
                print(trace(root),flush=True)


if __name__=='__main__':
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--live',action='store_true',required=True)
    parser.add_argument('--seconds',type=int,choices=(12,30),default=30)
    run(parser.parse_args().seconds)
