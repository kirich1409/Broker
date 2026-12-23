"""Offline recovery trial. The journal and deduplication belong to the test host."""
from contextlib import contextmanager
import json
import selectors
import subprocess as sp
import time

from event_series import binary, cli, command, job, publish, run


@contextmanager
def subscriber(root):
    with sp.Popen(command(root),stdin=sp.PIPE,stdout=sp.PIPE,bufsize=0) as p, selectors.DefaultSelector() as sel:
        sel.register(p.stdout,selectors.EVENT_READ)
        def read():
            if not sel.select(5):
                raise TimeoutError('no adapter reply')
            return json.loads(p.stdout.readline())
        try:
            for i,method,params in [(1,'server/discover',{}),(2,'events/stream',dict(name='job.finished',arguments=dict(channel='A')))]:
                p.stdin.write(json.dumps(dict(jsonrpc='2.0',id=i,method=method,params=params)).encode()+b'\n')
                msg=read()
                if i==1:
                    assert 'result' in msg
                else:
                    assert msg['method']=='notifications/events/active'
            yield read
        finally:
            p.terminate()


def check(root,broker):
    seen=set()
    expected=[]
    def add(data):
        expected.append(data)
        publish(root,'A'+str(len(expected)),data)
    def drain(read,count):
        for seq in range(count):
            ev=read()
            assert ev['method']=='notifications/events/event'
            p=ev['params']
            assert p['data']==expected[seq] and p['eventId']==expected[seq]['jobId']
            assert int(p['cursor'])==seq+1
            seen.add(p['eventId'])
        assert len(seen)==count
    for i in range(10):
        add(job(root,'late'+str(i)))
    with subscriber(root) as read:
        drain(read,10)
        before=cli(root,'submit','build','--root',root/'work','--request-id','disconnect','--','/bin/sleep','1')
        time.sleep(.2)
        assert cli(root,'status',before['job-id'])['state']=='running'
    result=cli(root,'wait',before['job-id'],'--timeout','5s')
    assert result['state']=='succeeded'
    add(dict(jobId=result['job-id'],state=result['state']))
    with subscriber(root) as read:
        for i in range(89):
            add(job(root,'stream'+str(i)))
        drain(read,100)
    print('10 late, one disconnected, 89 sequential, 100 unique',flush=True)
    broker.kill()
    broker.wait()
    with sp.Popen([binary,'serve','--state-dir',root/'state']) as restarted:
        try:
            for _ in range(100):
                try:
                    if cli(root,'status',before['job-id']).get('state')=='succeeded':break
                except (RuntimeError, ValueError):
                    pass
                time.sleep(.05)
            else:raise RuntimeError('restart failed')
            for data in expected:
                assert cli(root,'status',data['jobId'])['state']==data['state']
            with subscriber(root) as read:
                drain(read,100)
            print('100 results verified after restart, 210 notifications, 100 unique IDs')
        finally:
            restarted.terminate()


if __name__=='__main__':
    run(check)
