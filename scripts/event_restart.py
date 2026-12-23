"""Restart only the temporary OpenCode server while a test watch is active."""
import argparse
import time
from event_series import job, opencode, publish, run, trace


def experiment(root,api,session):
    if args.resume:
        (root/'resume').touch()
    sid=session['id']
    path='experimental/automation?sessionID='+sid
    api('session/'+sid+'/prompt',dict(text=(
        'Local test. Use list_mcp_events on broker_probe and automation_create to subscribe '
        'this same session to job.finished with arguments {"channel":"A"}. '
        'Create exactly one event automation expiring in 3 minutes with a prompt action in this session: '
        '"Reply with exact jobId and state from this event only. No tools." '
        'No code or shell actions. Do not poll. Finish now with READY after successful creation.')))
    def active():
        return sum(a=='active' for t,a,ch in trace(root))
    for _ in range(120):
        if active()==1 and api('session/'+sid).get('outcome')=='succeeded':
            break
        time.sleep(.25)
    else: raise RuntimeError('no active watch')
    def received(data):
        for _ in range(75):
            if any(data['jobId'] in p['text'] and data['state'] in p['text']
                   for m in api('session/'+sid+'/message') if m['type']=='assistant'
                   for p in m['content'] if p['type']=='text'):
                return True
            time.sleep(.25)
        return False
    first=job(root,'first')
    publish(root,'A1',first)
    assert received(first)
    time.sleep(2)
    print('before restart',active(),[x['runCount'] for x in api(path)],flush=True)
    api.restart()
    second=job(root,'second')
    publish(root,'A2',second)
    matched=received(second)
    print('after restart',active(),[(x['runCount'],x['status']) for x in api(path)],'second answer',matched)
    print(trace(root))
    assert matched and [x['runCount'] for x in api(path)]==[2]


if __name__=='__main__':
    parser=argparse.ArgumentParser()
    parser.add_argument('--live',required=True,action='store_true')
    parser.add_argument('--resume',action='store_true')
    args=parser.parse_args()
    run(lambda root,_:opencode(root,True,experiment))
