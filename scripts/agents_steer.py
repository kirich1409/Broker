"""Live Codex trial: steer the current turn five seconds into its first 45 s MCP wait."""
import argparse
import asyncio
from contextlib import asynccontextmanager
import json
import os
from pathlib import Path
import selectors
import subprocess as sp
import sys
import tempfile
import time
import tomllib

import agents_live as live


def now():
    return time.time_ns() // 1_000_000


def relay(tmp, name, short_wait=False, adaptive=None):
    """Observe requests unchanged. Optionally adjust the test tool description."""
    pending = {}
    with sp.Popen([live.binary, 'mcp', '--state-dir', tmp/'state'],
                  stdin=sp.PIPE, stdout=sp.PIPE) as broker, selectors.DefaultSelector() as sel, \
            (tmp/(name+'.wire')).open('a') as log:
        sel.register(sys.stdin.buffer, selectors.EVENT_READ, broker.stdin)
        sel.register(broker.stdout, selectors.EVENT_READ, sys.stdout.buffer)
        buffers = {key.fd: b'' for key in sel.get_map().values()}
        try:
            while True:
                for key, _ in sel.select():
                    chunk = os.read(key.fd, 65536)
                    if not chunk:
                        return
                    *frames, buffers[key.fd] = (buffers[key.fd]+chunk).split(b'\n')
                    for line in frames:
                        msg = json.loads(line)
                        ident = msg.get('id')
                        if (short_wait or adaptive) and key.data is sys.stdout.buffer:
                            result = msg.get('result')
                            for tool in result.get('tools', []) if isinstance(result, dict) else []:
                                if tool.get('name') == 'wait':
                                    if adaptive:
                                        tool['description'] = adaptive.description
                                    else:
                                        tool['description'] = tool['description'].replace('45000', '8000')
                                    line = json.dumps(msg).encode()
                        if adaptive and key.data is broker.stdin and msg.get('method') == 'tools/call':
                            p = msg['params']
                            if p.get('name') == 'wait' and p['arguments'].get('job-id'):
                                adaptive.apply(p['arguments'])
                                line = json.dumps(msg).encode()
                        key.data.write(line+b'\n')
                        key.data.flush()
                        params = msg.get('params') or {}
                        if key.data is broker.stdin and msg.get('method') == 'tools/call' and params.get('name') == 'wait':
                            pending[ident] = params['arguments'].get('timeout-ms')
                            print(now(), 'sent', ident, pending[ident], file=log, flush=True)
                        elif key.data is sys.stdout.buffer and ident in pending and 'method' not in msg:
                            print(now(), 'reply', ident, pending.pop(ident), file=log, flush=True)
        finally:
            broker.terminate()


def isolated_args(tmp, name):
    home = Path(os.environ.get('CODEX_HOME', Path.home()/'.codex'))
    cfg = home/'config.toml'
    settings = tomllib.loads(cfg.read_text()) if cfg.exists() else {}
    args = ['codex', 'app-server', '--stdio']
    for group in ('plugins', 'mcp_servers'):
        for key in settings.get(group, {}):
            if group == 'mcp_servers' and key == 'resource_broker':
                raise RuntimeError('use a test profile without a preconfigured resource_broker')
            args.extend(['-c', f'{group}.{key}.enabled=false'])
    command, guard = live.hook_config(tmp, name)
    args.extend(['-c', guard])
    prefix = 'mcp_servers.resource_broker.'
    for k, v in dict(command=sys.executable, args=[str(Path(__file__).resolve()), '--relay', str(tmp), name],
                     required=True).items():
        args.extend(['-c', prefix+k+'='+json.dumps(v, ensure_ascii=False)])
    return command, args


@asynccontextmanager
async def server(tmp, name, args):
    with (tmp/(name+'.err')).open('a') as err:
        proc = await asyncio.create_subprocess_exec(*args, cwd=tmp/name, stdin=sp.PIPE,
                                                    stdout=sp.PIPE, stderr=err, limit=8 << 20)
        try:
            send(proc, 1, 'initialize', dict(clientInfo=dict(name='broker_trial',version='0.1'),
                                             capabilities=dict(experimentalApi=True)))
            await response(proc, 1)
            send(proc, None, 'initialized', {})
            yield proc
        finally:
            proc.stdin.close()
            try:
                await asyncio.wait_for(proc.wait(), 5)
            except asyncio.TimeoutError:
                proc.kill()
                await proc.wait()


def send(proc, ident, method, params):
    msg = dict(method=method, params=params)
    if ident is not None:
        msg['id'] = ident
    proc.stdin.write(json.dumps(msg).encode()+b'\n')


async def receive(proc):
    line = await proc.stdout.readline()
    if not line:
        raise RuntimeError('unexpected EOF from app-server')
    msg = json.loads(line)
    if 'method' in msg and 'id' in msg:
        raise RuntimeError('unhandled server request: '+msg['method'])
    if 'error' in msg:
        raise RuntimeError(str(msg['error'])[:500])
    return msg


async def response(proc, ident):
    while True:
        msg = await receive(proc)
        if msg.get('id') == ident:
            return msg['result']


async def guard_info(proc, work, command):
    send(proc, 2, 'hooks/list', dict(cwds=[str(work)]))
    rows = (await response(proc, 2))['data']
    if any(row['errors'] for row in rows):
        raise RuntimeError('hook configuration error')
    guards = [h for row in rows for h in row['hooks'] if h.get('command') == command
              and h['source'] == 'sessionFlags' and h['enabled'] and h['eventName'] == 'preToolUse']
    if len(guards) != 1:
        raise RuntimeError('expected one configured Gradle hook')
    return guards[0]


def save_item(out, method, item):
    # Reuse the same checks as codex exec. Only persist the sanitized report.
    types = {'mcpToolCall':'mcp_tool_call', 'commandExecution':'command_execution',
             'agentMessage':'agent_message', 'fileChange':'file_change', 'userMessage':'user_message'}
    if item['type'] not in types:
        return
    record = dict(id=item['id'], type=types[item['type']])
    if item['type'] == 'mcpToolCall':
        record.update(tool=item['tool'], server=item['server'], status=item['status'],
                      arguments=item['arguments'],
                      result=dict(structured_content=(item.get('result') or {}).get('structuredContent')))
    elif item['type'] == 'commandExecution':
        record.update(command=item['command'], aggregated_output=item.get('aggregatedOutput') or '',
                      exit_code=item.get('exitCode'))
    elif item['type'] == 'agentMessage':
        record.update(text=item['text'])
    print(json.dumps(dict(type=method.replace('/', '.'),item=record)),file=out,flush=True)


async def session(tmp, name, activity, barrier, probe):
    work = tmp/name
    command, args = isolated_args(tmp, name)
    async with server(tmp, name, args) as proc:
        h = await guard_info(proc, work, command)
    # Scope trust to this exact reviewed guard command for this invocation.
    args += ['-c', 'hooks.state={'+json.dumps(h['key'])+'={trusted_hash='+json.dumps(h['currentHash'])+'}}']
    async with server(tmp, name, args) as proc:
        h = await guard_info(proc, work, command)
        if h['trustStatus'] != 'trusted':
            raise RuntimeError('guard was not trusted')
        send(proc, 3, 'thread/start', dict(cwd=str(work), ephemeral=True, sandbox='workspace-write',
                                           approvalPolicy='on-request', approvalsReviewer='auto_review'))
        thread = (await response(proc, 3))['thread']['id']
        print(name, 'ready', flush=True)
        if probe:
            return 0
        await barrier.wait()
        prompt = live.build_prompt(live.tasks[name][0])
        send(proc, 4, 'turn/start', dict(threadId=thread, input=[dict(type='text', text=prompt)]))
        turn = (await response(proc, 4))['turn']['id']
        observer = activity[name]
        wire = tmp/(name+'.wire')
        seen = 0
        sent = accepted = False
        first = None
        started = time.monotonic()
        def mark(action, **info):
            when = info.pop('ms', now())
            observer.events.append(dict(ms=when, action=action, **info))
            print(name, when, action, flush=True)
        with (tmp/(name+'.jsonl')).open('w') as out:
            while time.monotonic()-started < 600:
                observer.sample()
                if wire.exists():
                    lines = wire.read_text().splitlines(keepends=True)
                    for line in lines[seen:]:
                        if not line.endswith('\n'):
                            break
                        stamp, direction, ident, timeout = line.split()
                        seen += 1
                        mark('wait_'+direction, ms=int(stamp), rpc_id=ident, timeout_ms=int(timeout))
                        if first is None and direction == 'sent' and timeout == '45000':
                            first = (int(stamp), ident)
                        if first and ident == first[1] and direction == 'reply' and not sent:
                            raise RuntimeError('first wait finished before intervention')
                if first and not sent and now()-first[0] >= 5000:
                    send(proc, 5, 'turn/steer', dict(threadId=thread, expectedTurnId=turn,
                         input=[dict(type='text', text=live.qa_prompt.strip())]))
                    mark('steer_sent')
                    sent = True
                try:
                    msg = await asyncio.wait_for(receive(proc), .075)
                except asyncio.TimeoutError:
                    continue
                method, p = msg.get('method'), msg.get('params') or {}
                if msg.get('id') == 5:
                    if msg['result']['turnId'] != turn:
                        raise RuntimeError('steered wrong turn')
                    accepted = True
                    mark('steer_ack')
                if p.get('turnId') != turn and method != 'turn/completed':
                    continue
                if method in ('item/started','item/completed'):
                    item = p['item']
                    save_item(out,method,item)
                    if item['type'] == 'userMessage' and any(v.get('text') == live.qa_prompt.strip()
                                                              for v in item['content']):
                        mark('user_'+method.split('/')[1])
                    if item['type'] == 'agentMessage' and method == 'item/completed':
                        mark('agent_message')
                if method == 'turn/completed' and p['turn']['id'] == turn:
                    mark('turn_end', status=p['turn']['status'])
                    return 0 if accepted and p['turn']['status']=='completed' else 1
        raise TimeoutError(name)


async def main(tmp, probe):
    activity = {}
    broker = live.setup_trial(tmp, True, True, activity)
    try:
        for _ in range(250):
            if (tmp/'state/broker.sock').exists():
                break
            await asyncio.sleep(.02)
        sp.run([live.binary, 'capabilities', '--state-dir', tmp/'state'], check=True, stdout=sp.DEVNULL)
        names = ['csv'] if probe else list(live.tasks)
        barrier = asyncio.Barrier(len(names))
        async with asyncio.timeout(660), asyncio.TaskGroup() as group:
            sessions = {n:group.create_task(session(tmp,n,activity,barrier,probe)) for n in names}
    finally:
        broker.terminate()
        broker.wait(timeout=15)
    if not probe:
        live.report(tmp, {n:task.result() for n,task in sessions.items()}, True, activity)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument('--live', action='store_true', help='review the Gradle hook before running four paid sessions')
    mode.add_argument('--probe', action='store_true', help='check the setup without starting any model turn')
    mode.add_argument('--relay', nargs=2, help=argparse.SUPPRESS)
    options = parser.parse_args()
    if options.relay:
        relay(Path(options.relay[0]), options.relay[1])
    else:
        with tempfile.TemporaryDirectory(dir='/tmp',prefix='rb-steer-') as directory:
            tmp = Path(directory).resolve()
            print(tmp,flush=True)
            asyncio.run(main(tmp,options.probe))
