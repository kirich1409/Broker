"""Opt-in macOS acceptance with real client MCP APIs, no prompts or model endpoints."""
import argparse
import base64
from contextlib import contextmanager, ExitStack, closing
import http.client
import json
import os
from pathlib import Path
import re
import selectors
import shutil
import signal
import sqlite3
import subprocess as sp
import sys
import tempfile
import time

NAME = 'resource_broker'
OBSERVE = {'capabilities', 'status', 'wait'}
# Only the harness connects to OpenCode, via http.client on numeric loopback.
# Descendants have no outbound TCP, including the two MCP adapters.
POLICY = '''(version 1)
(allow default)
(deny network*)
(allow network-bind network-inbound (local unix-socket (subpath (param "ROOT"))))
(allow network-outbound (remote unix-socket (subpath (param "ROOT"))))
(deny file-write*)
(allow file-write* (subpath (param "ROOT")) (literal "/dev/null"))
'''
LISTENER = '(allow network-bind network-inbound (local tcp "localhost:*"))'
START = time.monotonic
LIMIT = 2 << 20


class Failure(Exception):
    """Only fixed, non-private descriptions reach the report."""


def check(ok, label):
    if not ok:
        raise Failure(label)


def elapsed(start):
    return round(1000 * (START() - start))


def environment(root, name):
    home = root / name
    env = dict(PATH='/usr/bin:/bin', LANG='en_US.UTF-8', HOME=str(home),
               GIT_CONFIG_NOSYSTEM='1', GIT_CONFIG_GLOBAL='/dev/null',
               OPENCODE_DISABLE_AUTOUPDATE='1', OPENCODE_DISABLE_MODELS_FETCH='1')
    for key in ('TMPDIR', 'CODEX_HOME', 'XDG_CONFIG_HOME', 'XDG_DATA_HOME', 'XDG_CACHE_HOME',
                'XDG_STATE_HOME', 'XDG_RUNTIME_DIR'):
        path = home / key
        path.mkdir(mode=0o700, parents=True)
        env[key] = str(path)
    return env


def isolated(root, argv, listener=False):
    return ['/usr/bin/sandbox-exec', '-D', 'ROOT='+str(root), '-p', POLICY+(LISTENER if listener else ''), *argv]


def group_signal(p, sig):
    # Never poll/wait for the session leader before the last group signal.
    # Its unreaped PID pins the group ID even if the client exited at EOF.
    if p.returncode is not None:
        return False
    try:
        os.killpg(p.pid, sig)
        return True
    except (ProcessLookupError, PermissionError):
        # Darwin reports EPERM when the only member left is a zombie.
        return False


@contextmanager
def process(root, env, cwd, argv, listener=False):
    p = sp.Popen(isolated(root, argv, listener), env=env, cwd=cwd, stdin=sp.PIPE, stdout=sp.PIPE,
                 stderr=sp.DEVNULL, start_new_session=True)
    try:
        yield p
    finally:
        try:
            if group_signal(p, signal.SIGTERM):
                end = START()+1
                while group_signal(p, 0):
                    if START() >= end:
                        group_signal(p, signal.SIGKILL)
                        break
                    time.sleep(.025)
        finally:
            p.stdin.close()
            p.stdout.close()
            p.wait(3)


class Lines:
    def __init__(self, process):
        self.p, self.buffer = process, b''

    def line(self, deadline):
        with selectors.DefaultSelector() as selector:
            selector.register(self.p.stdout, selectors.EVENT_READ)
            while b'\n' not in self.buffer:
                left = deadline-START()
                check(left > 0 and selector.select(left), 'client_timeout')
                chunk = os.read(self.p.stdout.fileno(), 65536)
                check(chunk and len(self.buffer)+len(chunk) <= LIMIT, 'client_output')
                self.buffer += chunk
        line, _, self.buffer = self.buffer.partition(b'\n')
        return line.decode().strip()


def broker_version(text):
    data = json.loads(text)
    name, commit = data['version'], data['commit']
    if name == 'dev':
        check(commit == 'unknown', 'broker_version')
    else:
        check(re.fullmatch(r'[0-9a-f]{40}', commit) and
              (name == 'dev-'+commit[:12] or re.fullmatch(r'v\d+\.\d+\.\d+', name)), 'broker_version')
    return {'version':name,'commit':commit}


def result(data, conflict=False):
    if conflict:
        check(data.get('isError') and json.loads(data['content'][0]['text'])['data']['reason']=='request_conflict',
              'request_conflict')
        return
    check(not data.get('isError') and isinstance(data.get('structuredContent'), dict), 'tool_response')
    return data['structuredContent']


class Codex(Lines):
    def rpc(self, method, params):
        self.seq += 1
        self.p.stdin.write(json.dumps(dict(id=self.seq, method=method, params=params)).encode()+b'\n')
        self.p.stdin.flush()
        end = START()+15
        while True:
            msg = json.loads(self.line(end))
            if 'id' not in msg:
                continue  # notifications only; never approve a server request
            check(msg['id'] == self.seq and 'method' not in msg, 'codex_protocol')
            return msg

    def ready(self, mode):
        self.seq = 0
        hello = self.rpc('initialize', dict(clientInfo=dict(name='brokerQA', version='1.0'),
                                            capabilities=dict(experimentalApi=True)))
        check('result' in hello, 'codex_initialize')
        self.p.stdin.write(b'{"method":"initialized"}\n')
        thread = self.rpc('thread/start', dict(ephemeral=True, sandbox='read-only', approvalPolicy='never'))
        self.thread = thread['result']['thread']['id']
        status = self.rpc('mcpServerStatus/list', dict(threadId=self.thread))['result']
        servers = [x for x in status['data'] if x['name'] == NAME]
        check(not status.get('nextCursor') and len(servers) == (mode != 'removed'), 'codex_registration')
        if servers:
            tools = set(servers[0]['tools'])
            check(tools == OBSERVE if mode == 'observe' else OBSERVE | {'submit', 'cancel', 'logs'} <= tools,
                  'codex_tools')

    def call(self, tool, args, deny=False, conflict=False):
        msg = self.rpc('mcpServer/tool/call', dict(threadId=self.thread, server=NAME, tool=tool, arguments=args))
        if deny:
            err = msg.get('error', {})
            check(err.get('code') == -32602 and f'unknown tool "{tool}"' in err.get('message', ''), 'codex_denial')
            return
        return result(msg['result'], conflict)


class OpenCode(Lines):
    def api(self, path, body=None, expected=200, auth=True):
        headers = {'Content-Type': 'application/json'}
        if auth:
            headers['Authorization'] = self.auth
        with closing(http.client.HTTPConnection('127.0.0.1', self.port, timeout=14)) as conn:
            conn.request('GET' if body is None else 'POST', '/api/'+path,
                         None if body is None else json.dumps(body), headers)
            response = conn.getresponse()
            check(response.status == expected, 'opencode_http_'+str(response.status))
            data = response.read(LIMIT+1)
            check(len(data) <= LIMIT, 'opencode_size')
            if auth:
                obj = json.loads(data)
                return obj.get('data', obj)

    def ready(self, mode):
        end = START()+15
        url = re.fullmatch(r'http://127\.0\.0\.1:(\d+)', self.line(end).split()[-1])
        check(url, 'opencode_loopback')
        self.port = int(url[1])
        password = self.line(end).split()[-1]
        self.auth = 'Basic '+base64.b64encode(('opencode:'+password).encode()).decode()
        self.api('mcp', expected=401, auth=False)
        self.session = self.api('session', {'title': 'Broker acceptance'})['id']
        start = START()
        while START() < end:
            states = [x['status']['status'] for x in self.api('mcp') if x['name'] == NAME]
            if mode == 'removed':
                check(not states, 'opencode_still_configured')
                if START()-start >= 2:
                    return
            elif states == ['connected']:
                return
            check('failed' not in states, 'opencode_registration')
            time.sleep(.1)
        raise Failure('opencode_timeout')

    def call(self, tool, args, deny=False, conflict=False):
        response = self.api('experimental/mcp/'+NAME+'/app/call',
                            dict(sessionID=self.session, name=tool, arguments=args), 403 if deny else 200)
        if deny:
            check(response.get('_tag') == 'ForbiddenError' and f'no tool "{tool}"' in response.get('message', ''),
                  'opencode_denial')
            return
        return result(response, conflict)


def request(key, root, *argv):
    return {'request-id': key, 'task-id': key, 'workload': 'build', 'root': str(root),
            'cwd': '.', 'argv': list(argv), 'timeout': '15s'}


def capabilities(client):
    data = client.call('capabilities', {})
    check(data['workloads'] == [{'workload':'build', 'available':True}] and not data['resources'], 'capabilities')


def verify_queue(snapshot, first, second, conflict):
    q = snapshot['queue']
    reasons = ['workspace_busy', 'pool_full'] if conflict else ['pool_full']
    check(snapshot['job-id'] == second and snapshot['state'] == 'queued' and
          snapshot['reason'] == reasons[0] and q['reasons'] == reasons and
          q['used'] == q['capacity'] == q['position'] == 1, 'queue_state')
    holders = q['holders']
    check(len(holders) == 1 and holders[0]['job-id'] == first and
          holders[0]['workspace-conflict'] is conflict, 'queue_holder')


def terminal(client, job, state='succeeded'):
    final = client.call('wait', {'job-id':job,'timeout-ms':9000})
    check(final['job-id'] == job and final['state'] == state, 'wait_final')
    if state == 'succeeded':
        check(final['exit-code'] == 0, 'exit_code')
    else:
        check(final['started-at-ms'] is None, 'cancelled_started')
    return final


def pair(a, b, roots, label, conflict):
    hold = request(label+'-holder', roots[0], '/bin/sleep', '4')
    next_job = request(label+'-next', roots[0] if conflict else roots[1], '/bin/echo', 'ready')
    first = a.call('submit', hold)
    first_id = first['job-id']
    end = START()+2
    while b.call('status', {'job-id':first_id})['state'] != 'running':
        check(START()<end, 'holder_start')
        time.sleep(.03)
    second = b.call('submit', next_job)
    second_id = second['job-id']
    check(not first['replayed'] and not second['replayed'] and first_id != second_id, 'unique_ids')
    check(second['state']=='queued', 'second_not_queued')
    verify_queue(a.call('status', {'job-id':second_id}), first_id, second_id, conflict)
    replay = a.call('submit', next_job)
    check(replay['replayed'] and replay['job-id']==second_id, 'replay')
    a.call('submit', dict(next_job, argv=['/bin/echo','changed']), conflict=True)
    verify_queue(b.call('wait', {'job-id':second_id,'timeout-ms':150}), first_id, second_id, conflict)
    if conflict:
        a.call('cancel', {'job-id':second_id})
        outcome = terminal(b, second_id, 'cancelled')
        check(b.call('status', {'job-id':first_id})['state']=='running', 'holder_interrupted')
    done = terminal(b, first_id)
    if not conflict:
        outcome = terminal(a, second_id)
        check(outcome['started-at-ms'] >= done['finished-at-ms'], 'overlap')
        log = b.call('logs', {'job-id':second_id,'stream':'stdout','offset':0,'limit':64})
        check(base64.b64decode(log['data-base64']) == b'ready\n', 'output')
    wait = outcome['wait-ms']
    check(type(wait) is int and wait >= 0, 'wait_ms')
    return first_id, second_id, dict(case=label, wait_ms=wait, state=outcome['state'],
                                     reasons=['workspace_busy','pool_full'] if conflict else ['pool_full'])


def verify_db(state, ids):
    with closing(sqlite3.connect((state/'broker.sqlite').as_uri()+'?mode=ro', uri=True, timeout=2)) as db:
        rows = db.execute('''SELECT job_id,state,root_path,accepted_at_ms,started_at_ms,finished_at_ms,
                             released_at_ms,request_id FROM jobs ORDER BY sequence''').fetchall()
    check(len(rows)==6 and [r[0] for r in rows]==ids and len(set(ids))==6 and
          len({r[7] for r in rows})==6 and all(r[6] is not None for r in rows), 'database')
    for i in range(0,6,2):
        a,b = rows[i:i+2]
        check(a[1]=='succeeded' and a[4] <= b[3] < a[5], 'db_overlap')
        if i==4:
            check(a[2]==b[2] and b[1]=='cancelled' and b[4] is None,'db_cancelled')
        else:
            check(a[2]!=b[2] and b[1]=='succeeded' and b[4]>=a[6], 'db_order')


def run(root, cli, report):
    state = root/'state'
    keys = ('codex','opencode')
    env = {name:environment(root,name) for name in ('broker',*keys)}
    files = {'codex':Path(env['codex']['CODEX_HOME'])/'config.toml',
             'opencode':Path(env['opencode']['XDG_CONFIG_HOME'])/'opencode/opencode.json'}
    seed = {'codex':b'cli_auth_credentials_store = "file"\nmcp_oauth_credentials_store = "file"\ncheck_for_update_on_startup = false\n',
            'opencode':b'{"experimental":{"mcp_apps":true}}\n'}
    for key in keys:
        files[key].parent.mkdir(exist_ok=True)
        files[key].write_bytes(seed[key])
    roots = [root/'a', root/'b']
    for path in roots:
        path.mkdir(mode=0o700)

    def invoke(which, name, *args):
        return sp.check_output(isolated(root,[cli[which],*args]),cwd=root, env=env[name], stdin=sp.DEVNULL,
                               stderr=sp.DEVNULL, timeout=10, text=True)

    def setup(name, mode, undo=False):
        start = START()
        args = ['setup', name,'--user','--mcp','--state-dir', str(state)]
        if undo:
            args.append('--undo')
        elif mode=='full':
            args.append('--full-access')
        plan = invoke('broker', name, *args)
        match = re.search(r'--apply ([a-f0-9]{64})$', plan)
        check(match, 'setup_preview')
        invoke('broker',name,*args,'--apply',match[1])
        if undo:
            check(files[name].read_bytes()==seed[name], 'setup_undo')
        return elapsed(start)

    report['stage']='versions'
    report['broker']=broker_version(invoke('broker','broker','--version','--json'))
    versions={}
    for name in keys:
        text=invoke(name,name,'--version').strip()
        match=re.fullmatch(r'(?:codex-cli |opencode v)(\d+\.\d+\.\d+)',text)
        check(match, 'client_version')
        versions[name]=match[1]
    report['clients']=versions
    report['stage']='coordinator'
    invoke('broker','broker','init','minimal','--state-dir',str(state),'--apply')
    ids=[]
    report['phases']={}
    with process(root,env['broker'],root,[cli['broker'],'serve','--state-dir',str(state)]) as server:
        end=START()+8
        while not (state/'broker.sock').is_socket():
            check(group_signal(server, 0) and START()<end,'server_start')
            time.sleep(.05)
        for mode in ('full','observe','removed'):
            timings=report['phases'][mode]={}
            clients=[]
            with ExitStack() as stack:
                for i,key in enumerate(keys):
                    report['stage']=mode+'_'+key
                    t=timings[key]={}
                    if mode!='removed':
                        t['setup_ms']=setup(key,mode)
                    start=START()
                    argv = ['app-server'] if i==0 else ['serve','--hostname','127.0.0.1','--port','0']
                    p=stack.enter_context(process(root,env[key],roots[i],[cli[key],*argv],listener=i==1))
                    client=(Codex if i==0 else OpenCode)(p)
                    client.ready(mode)
                    if mode!='removed':
                        capabilities(client)
                    t['ready_ms']=elapsed(start)
                    clients.append(client)
                if mode=='full':
                    report['pairs']=[]
                    for label,reverse,conflict in (('codex_first',False,False),('opencode_first',True,False),
                                                   ('same_root',False,True)):
                        report['stage']=label
                        stride=-1 if reverse else 1
                        a,b=clients[::stride]
                        first, second, stats=pair(a,b,roots[::stride],label,conflict)
                        ids.extend((first, second))
                        report['pairs'].append(stats)
                if mode=='observe':
                    for i,c in enumerate(clients):
                        report['stage']='observe_check_'+keys[i]
                        check(c.call('status', {'job-id':ids[1]})['state']=='succeeded','observe_status')
                        terminal(c,ids[0])
                        c.call('submit',request(keys[i]+'-denied',roots[i],'/bin/echo','denied'),deny=True)
                        c.call('cancel',{'job-id':ids[1]},deny=True)
                        c.call('logs',{'job-id':ids[1],'stream':'stdout','offset':0,'limit':64},deny=True)
            if mode!='removed':
                for key in keys:
                    report['stage']='undo_'+key
                    timings[key]['undo_ms']=setup(key,mode,True)
        check(group_signal(server, 0),'server_exit')
    report['stage']='database'
    verify_db(state,ids)
    report.update(stage='done',jobs=len(ids),replays=3,conflicts=3,
                  denials={'submit':2,'cancel':2,'logs':2},removed=2)


def main():
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--broker',default=str(Path(__file__).resolve().parents[1]/'broker'))
    parser.add_argument('--codex',default='codex')
    parser.add_argument('--opencode',default='opencode')
    args=parser.parse_args()
    start=START()
    report={'stage':'preflight','ok':False}

    def stop(*_):
        raise Failure('interrupted')

    signal.signal(signal.SIGTERM,stop)
    signal.signal(signal.SIGALRM,stop)
    signal.alarm(150)
    try:
        check(sys.platform=='darwin','requires_macos')
        cli={}
        for name,value in vars(args).items():
            path=shutil.which(value)
            check(path,'missing_'+name)
            cli[name]=str(Path(path).absolute())
        with tempfile.TemporaryDirectory(prefix='rb80-',dir='/private/tmp') as tmp:
            run(Path(tmp),cli,report)
        report['ok']=True
    except Failure as e:
        report['error']=str(e)
    except (Exception,KeyboardInterrupt) as e:
        # Never forward client stderr, paths, local auth or RPC content.
        report['error']=type(e).__name__
    finally:
        signal.alarm(0)
    print(json.dumps(dict(report,total_ms=elapsed(start)),sort_keys=True))
    return 0 if report['ok'] else 1


if __name__=='__main__':
    sys.exit(main())
