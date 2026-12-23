"""One fixed 24-second job per clean test session. Measure OpenCode server only."""
import argparse
import subprocess as sp
import time
from event_series import cli, opencode, publish, run, trace


def sample(pid):
    rss,cpu=sp.check_output(['ps','-p',str(pid),'-o','rss=,time='],text=True).split()
    mins,secs=cpu.split(':')
    return int(rss)/1024,int(mins)*60+float(secs)


def trial(root,api,session):
    wait=(root/'wait-mode').exists()
    sid='session/'+session['id']
    base,cpu=sample(api.pid)
    peak=base
    receipt=cli(root,'submit','build','--root',root/'work','--request-id','cost',
                '--','/bin/sleep','24')
    jid=receipt['job-id']
    (root/'job').write_text(jid)
    text=('Local test. Call broker_probe wait repeatedly until succeeded. Reply only with exact jobId and state. No other tools.'
          if wait else 'Local test. Use list_mcp_events on broker_probe and automation_create to subscribe '
          'this same session to job.finished with arguments {"channel":"A"}. '
          'Create exactly one event automation expiring in 2 minutes with a prompt action in this session: '
          '"Reply with exact jobId and state from this event only. No tools." '
          'No code or shell actions. Do not poll. Finish now with READY after successful creation.')
    api(sid+'/prompt',dict(text=text))
    start=time.monotonic()
    sent=False
    while time.monotonic()-start<65:
        peak=max(peak,sample(api.pid)[0])
        if not wait and not sent and time.monotonic()-start>=24:
            done=cli(root,'wait',jid,'--timeout','2s')
            assert done['state']=='succeeded'
            publish(root,'A1',dict(jobId=jid,state=done['state']))
            sent=True
        if api(sid).get('outcome')=='succeeded' and any(
                jid in p['text'] and 'succeeded' in p['text'] for m in api(sid+'/message')
                if m['type']=='assistant' for p in m['content'] if p['type']=='text'):
            print('wait' if wait else 'push',api(sid)['tokens'],'cpu s',round(sample(api.pid)[1]-cpu,2),
                  'base/peak MiB',round(base),round(peak),'elapsed',round(time.monotonic()-start,2),trace(root))
            return
        time.sleep(.5)
    raise RuntimeError('no matching reply')


def measure(root,_):
    if mode=='wait':
        (root/'wait-mode').touch()
    opencode(root,True,trial)


if __name__=='__main__':
    parser=argparse.ArgumentParser()
    parser.add_argument('--live',required=True,action='store_true')
    parser.parse_args()
    for mode in ('push','wait'):
        run(measure)
