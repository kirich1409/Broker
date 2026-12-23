"""Two independent OpenCode sessions, one explicitly dedicated ADB target.
The local stdio relay exposes only lease operations and masks secrets and serials.
"""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
import sqlite3
import subprocess as sp
import sys
import tempfile
import threading
import time

from event_probe import binary, now, opencode

allowed = {'acquire', 'wait', 'status', 'confirm', 'access', 'release'}


def relay(folder):
    state = folder.parent/'state'
    ticket = None
    own = None
    alias = 'local-ticket-'+folder.name
    with sp.Popen([binary, 'mcp', '--state-dir', state], stdin=sp.PIPE,
                  stdout=sp.PIPE, text=True) as proc:
        try:
            for line in sys.stdin:
                req = json.loads(line)
                with (folder/'wire').open('a') as log:
                    print('request',req.get('method'),req.get('id'),file=log)
                params = req.get('params') or {}
                tool = params.get('name') if req.get('method') == 'tools/call' else None
                if tool:
                    args = params.get('arguments', {})
                    valid = tool in allowed
                    if tool in ('access', 'release'):
                        valid = valid and ticket and args.get('lease-id') == alias
                        args['lease-id'] = ticket
                    elif tool != 'acquire':
                        valid = valid and own and args.get('acquire-id') == own
                    elif args.get('request-id') != folder.name:
                        valid = False
                    if not valid:
                        print(json.dumps(dict(jsonrpc='2.0', id=req['id'],
                              error=dict(code=-32602,message='Use only your own test lease'))), flush=True)
                        continue
                print(json.dumps(req), file=proc.stdin, flush=True)
                if 'id' not in req:
                    continue
                while True:
                    res = json.loads(proc.stdout.readline())
                    with (folder/'wire').open('a') as log:
                        print('response',res.get('id'),list(res),file=log)
                    if 'method' in res:
                        print(json.dumps(res),flush=True)
                        if req.get('method') == 'subscriptions/listen':
                            res=None
                            break
                    if res.get('id') == req['id']:
                        break
                if res is None:continue
                result = res.get('result', {})
                if 'tools' in result:
                    result['tools'] = [t for t in result['tools'] if t['name'] in allowed]
                if tool:
                    data = result.get('structuredContent') or {}
                    if tool == 'acquire' and 'acquire-id' in data:
                        own = data['acquire-id']
                    if data.get('lease-id'):
                        ticket = data['lease-id']
                        data['lease-id'] = alias
                    if 'targets' in data:
                        targets = data.pop('targets')
                        config = json.loads((folder.parent/'target').read_text())
                        assert len(targets)==1 and targets[0]['connection']['address']==config
                        data['verified-target'] = True
                    if data:
                        result['content'] = [dict(type='text', text=json.dumps(data))]
                    status = data.get('state','error')
                    with (folder/'log').open('a') as log:
                        print(now(),tool,status,file=log)
                    if tool=='release' and ticket and status in ('released','releasing'):
                        old = sp.run([binary,'access','--state-dir',state,'--lease-file','-'],
                                     input=ticket, text=True, capture_output=True, timeout=10)
                        if old.returncode and 'lease_inactive' in old.stdout+old.stderr:
                            (folder/'revoked').touch()
                print(json.dumps(res),flush=True)
        finally:
            proc.terminate()


def live(root):
    barrier = threading.Barrier(2)
    def agent(name):
        folder = root/name
        (folder/'work').mkdir(parents=True)
        def run(_,api,session):
            sid='session/'+session['id']
            barrier.wait(timeout=45)
            api(sid+'/prompt',dict(text=(
                f'Use only broker_probe MCP. Acquire one Android phone with request-id "{name}" '
                'and needs [{"type":"android"}]. '
                'If queued, call wait with acquire-id and timeout-ms 8000 until offered. '
                'When offered, confirm once, then call access once with your returned lease-id, '
                'then release with that same lease-id. Do not use any other tools. '
                'Never print credentials. Reply DONE after release.')))
            for _ in range(240):
                if api(sid).get('outcome'):
                    return
                time.sleep(.4)
            raise TimeoutError(name)
        opencode(folder,True,run,server_command=[sys.executable,str(Path(__file__).resolve()),
                                               '--relay',str(folder)])

    start=now()
    with ThreadPoolExecutor(2) as pool:
        list(pool.map(agent,['agent-a','agent-b']))
    events=[]
    for name in ['agent-a','agent-b']:
        for line in (root/name/'log').read_text().splitlines():
            t,tool,state=line.split()
            events.append((int(t)-start,name,tool,state))
    for e in sorted(events):
        print(*e,flush=True)
    with sqlite3.connect(root/'state/broker.sqlite') as db:
        rows=db.execute('SELECT request_id,state FROM leases ORDER BY sequence').fetchall()
        assert len(rows)==2 and all(r[1]=='released' for r in rows),rows
        assert db.execute('SELECT count(*) FROM lease_holds').fetchone()==(0,)
    first,second=[r[0] for r in rows]
    def at(name,tool,states):
        matches=[t for t,n,m,s in events if n==name and m==tool and s in states]
        assert len(matches)==1,(name,tool,matches)
        return matches[0]
    assert at(second,'acquire',['queued'])<at(first,'release',['releasing','released'])
    for name in (first,second):
        assert at(name,'confirm',['granted'])<=at(name,'access',['granted'])<=at(name,'release',['releasing','released'])
        assert (root/name/'revoked').exists()
    assert at(first,'access',['granted'])<at(second,'confirm',['granted'])
    assert not list((root/'state/providers').glob('.adb-*.json'))
    print('PASS: two verified grants, queued contender, both tickets revoked, zero holds')


def archive_history(state):
    source = state/'broker.sqlite'
    if not source.exists():
        return
    archive = binary.parent/'.state'/'android-tests'
    archive.mkdir(mode=0o700, parents=True, exist_ok=True)
    path = archive/f'{time.time_ns()}.sqlite'
    path.touch(mode=0o600, exist_ok=False)
    with sqlite3.connect(source.as_uri()+'?mode=ro', uri=True) as db, sqlite3.connect(path) as out:
        db.backup(out)
        out.execute('PRAGMA journal_mode=DELETE').fetchone()
    print('SQLite history:', path, flush=True)


def test(serial,adb):
    with tempfile.TemporaryDirectory(dir='/tmp',prefix='rb-android-') as tmp:
        root=Path(tmp).resolve()
        state=root/'state'
        state.mkdir(mode=0o700)
        (root/'target').write_text(json.dumps(serial))
        args=[str(binary.parent/'providers/android_adb.py'),'--serial',serial,'--adb',adb]
        (state/'broker.toml').write_text(
            '[pools.compute]\ncapacity=1\n[workloads.build]\npool="compute"\n'
            '[leases]\nttl="45s"\noffer="30s"\n[providers.phone]\ncommand="python3"\nargs='+json.dumps(args))
        try:
            with sp.Popen([binary,'serve','--state-dir',state]) as proc:
                try:
                    for _ in range(100):
                        if (state/'broker.sock').exists():break
                        time.sleep(.05)
                    caps=json.loads(sp.check_output([binary,'capabilities','--state-dir',state]))
                    if not any(r.get('state')=='free' for r in caps['resources']):
                        raise RuntimeError('No free dedicated phone. Check ADB transport and boot identity.')
                    try:
                        live(root)
                    except Exception:
                        for f in root.glob('agent-*/wire'):print(f.name,f.read_text()[-600:])
                        raise
                finally:
                    proc.terminate()
        finally:
            archive_history(state)


if __name__=='__main__':
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--relay',type=Path,help=argparse.SUPPRESS)
    parser.add_argument('--dedicated-serial')
    parser.add_argument('--adb',default='adb')
    parser.add_argument('--live',action='store_true')
    args=parser.parse_args()
    if args.relay:relay(args.relay)
    elif args.live and args.dedicated_serial:test(args.dedicated_serial,args.adb)
    else:parser.error('expected --live --dedicated-serial SERIAL')
