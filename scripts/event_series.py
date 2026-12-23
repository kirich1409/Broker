"""Instrumented OpenCode and offline adapter tests. Only --live uses model quota."""
import argparse
from datetime import datetime, timezone
import json
from pathlib import Path
import subprocess as sp
import tempfile
import time

from event_matrix import CHANNELS, cli, record, trace, trial
from event_probe import EVENT, binary, command, now, opencode


def stream(root, ch, emit, meta, cursor=None):
    seq=1
    if (root/'resume').exists():
        seq=1+int(cursor or 0)
    while True:
        path=root/f'{ch}{seq}'
        if not path.exists():
            time.sleep(.025)
            continue
        data=json.loads(path.read_text())
        record(root,'sent',path.name)
        emit(method='notifications/events/event',params=dict(
            _meta=meta,eventId=data['jobId'],name=EVENT,cursor=str(seq),data=data,
            timestamp=datetime.now(timezone.utc).isoformat(timespec='milliseconds').replace('+00:00','Z')))
        seq+=1


def job(root,key,seconds=0):
    r=cli(root,'submit','build','--root',root/'work','--request-id',key,
          '--','/bin/sleep',str(seconds))
    result=cli(root,'wait',r['job-id'],'--timeout','10s')
    assert result['state']=='succeeded'
    return dict(jobId=result['job-id'],state=result['state'])


def publish(root,key,data):
    tmp=root/'new'
    tmp.write_text(json.dumps(data))
    tmp.replace(root/key)


def experiment(root,api,sessions,prompt):
    results={}
    snapshots={}
    start=now()
    def sample(ch):
        sid=sessions[ch]
        entries=api('experimental/automation?sessionID='+sid)
        assert len(entries)==1
        entry=entries[0]
        inbox=api('session/'+sid+'/inbox')
        messages=api('session/'+sid+'/message?limit=100')
        text=[p['text'] for m in messages if m['type']=='assistant'
              for p in m['content'] if p['type']=='text']
        def ids(obj):
            return [k for k,v in results.items() if v['jobId'] in str(obj)]
        summary=dict(runs=entry.get('runCount'),outcome=entry.get('lastOutcome'),
                     inbox=ids(inbox),delivered=ids([m.get('text') for m in messages if m['type']!='assistant']),
                     answers=[k for k in ids(text) if any(results[k]['jobId'] in t and results[k]['state'] in t for t in text)],
                     qa=sum('Q72' in t and '25%' in t for t in text),
                     errors=sum(bool(m.get('error')) for m in messages))
        if snapshots.get(ch)!=summary:
            snapshots[ch]=summary
            print(now()-start,ch,json.dumps(summary),flush=True)
        return messages

    def send(key):
        publish(root,key,results[key])
        print(now()-start,'published',key,flush=True)

    previous={ch:{m['id'] for m in api('session/'+sid+'/message')} for ch,sid in sessions.items()}
    for ch in CHANNELS:
        results[ch+'1']=job(root,ch+'1')
        prompt(ch,'Independent QA task. Call broker_probe review once with channel '+ch+
               ' and report its code and failure percentage. No other tools.')
    paired=(root/'paired').exists()
    deferred=(root/'deferred').exists()
    pending=dict.fromkeys(CHANNELS,6000) if paired or deferred else dict(A=500,B=6000,C=6000,D=13500)
    until=time.monotonic()+42
    while time.monotonic()<until:
        for t,a,ch in trace(root):
            if a=='review-start' and ch in pending and now()-int(t)>=pending[ch]:
                if deferred:
                    if not (root/('ready'+ch)).exists():
                        print(now()-start,'held',ch)
                        (root/('ready'+ch)).touch()
                    if not any(a=='review-end' and c==ch for _,a,c in trace(root)):
                        continue
                    history=api('session/'+sessions[ch]+'/message')
                    if not any(m['type']=='idle' and m['id'] not in previous[ch] for m in history):
                        continue
                send(ch+'1')
                del pending[ch]
        for ch in CHANNELS:
            sample(ch)
        time.sleep(.2)
    print('busy results',snapshots,'missing review',pending,flush=True)
    for ch in CHANNELS:
        key=ch+'1'
        if key not in snapshots[ch]['answers']:
            result=cli(root,'status',results[key]['jobId'])
            assert result['state']==results[key]['state']
            print('recovered via status',key)
    for ch,sid in sessions.items():
        msgs=sample(ch)
        print(ch,'busy texts',[(m['type'],[p['text'][:320] for p in m.get('content',[]) if p['type']=='text'])
                               for m in reversed(msgs) if m['type']=='assistant'])
        auto=api('experimental/automation?sessionID='+sid)[0]
        print(ch,'action',auto['action'].get('prompt','')[:250])
    if paired or deferred:
        print('trace',[(int(t)-start,a,c) for t,a,c in trace(root)])
        if deferred:
            assert not pending and all(snapshots[c]['qa'] and snapshots[c]['answers']==[c+'1'] for c in CHANNELS)
        return
    for key in ['A2','B2','C2','C3','C4','D2']:
        results[key]=job(root,key)
    prompt('A','Without tools, write 45 numbered short QA checks for a CSV parser, each with a concrete example. End with CSVEND.')
    send('B2')
    for key in ('C2','C3','C4'):
        send(key)
    send('D2')
    generating=False
    until=time.monotonic()+40
    while time.monotonic()<until:
        for ch in CHANNELS:
            messages=sample(ch)
            if ch=='A' and not generating:
                for m in messages:
                    if m['type']=='assistant' and not m.get('finish') and any(
                        p['type']=='text' and len(p['text'])>25 for p in m['content']):
                        send('A2')
                        generating=True
                        break
        time.sleep(.2)
    print('generation overlap',generating,'final',snapshots)
    for ch,sid in sessions.items():
        msgs=sample(ch)
        print(ch,'tokens',api('session/'+sid).get('tokens'),'CSVEND',any(
            'CSVEND' in str(m.get('content')) for m in msgs if m['type']=='assistant'))
    print('trace',[(int(t)-start,a,c) for t,a,c in trace(root)])


def run(fn):
    with tempfile.TemporaryDirectory(dir='/tmp',prefix='rb-series-') as td:
        root=Path(td).resolve()
        (root/'work').mkdir()
        (root/'state').mkdir(mode=0o700)
        (root/'matrix').touch()
        (root/'series').touch()
        with sp.Popen([binary,'serve','--state-dir',root/'state']) as broker:
            try:
                for _ in range(100):
                    if (root/'state/broker.sock').exists():break
                    time.sleep(.05)
                fn(root,broker)
            finally:
                broker.terminate()


if __name__=='__main__':
    parser=argparse.ArgumentParser()
    parser.add_argument('--live',required=True,action='store_true')
    mode=parser.add_mutually_exclusive_group()
    mode.add_argument('--paired',action='store_true')
    mode.add_argument('--deferred',action='store_true')
    args=parser.parse_args()
    def live(root,_):
        if args.deferred:
            (root/'deferred').touch()
        if args.paired:
            (root/'paired').touch()
        opencode(root,True,lambda *args:trial(*args,0,experiment))
    run(live)
