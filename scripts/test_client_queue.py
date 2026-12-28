"""Contract checks only. Never invoke a client, broker, model or network."""
import json
import os
from pathlib import Path
import tempfile
import time
import unittest
from unittest.mock import patch

import client_queue as q


class ClientQueueTest(unittest.TestCase):
    def test_eof_with_orphan(self):
        # A synthetic leader exits first, leaving a child that ignores TERM.
        cmd = ['/bin/sh', '-c', '(trap "" TERM; echo ready; exec /bin/sleep 8 >/dev/null) & exit 1']
        with tempfile.TemporaryDirectory() as tmp, patch.object(q, 'isolated', return_value=cmd):
            with q.process(tmp, {}, tmp, []) as leader:
                reader = q.Lines(leader)
                self.assertEqual(reader.line(time.monotonic()+3), 'ready')
                with self.assertRaisesRegex(q.Failure, 'client_output'):
                    reader.line(time.monotonic()+3)
            end = time.monotonic()+.5
            while time.monotonic() < end:
                try:
                    os.killpg(leader.pid, 0)
                except (ProcessLookupError, PermissionError):
                    return
                time.sleep(.025)
            self.fail('client descendant survived teardown')

    def test_isolation(self):
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, {'OPENAI_API_KEY':'private'}):
            env = q.environment(Path(tmp), 'test')
            self.assertNotIn('OPENAI_API_KEY', env)
            for key in ('HOME','TMPDIR','CODEX_HOME','XDG_CONFIG_HOME','XDG_STATE_HOME','XDG_CACHE_HOME'):
                self.assertTrue(Path(env[key]).is_relative_to(tmp))
            command = q.isolated(tmp, ['test'], listener=True)
            self.assertEqual(command[0], '/usr/bin/sandbox-exec')
            self.assertIn('(deny network*)', command[4])
            self.assertNotIn('remote tcp', command[4])

    def test_broker_metadata(self):
        sha = 'a'*40
        tag = 'dev-'+sha[:12]
        good = {'version': tag, 'commit': sha}
        self.assertEqual(q.broker_version(json.dumps(dict(good, secret='hidden'))), good)
        for value in (dict(good, version='dev-'+12*'b'), dict(good, commit='hidden')):
            with self.assertRaises(q.Failure):
                q.broker_version(json.dumps(value))

    def test_evidence(self):
        queue = dict(used=1, capacity=1, position=1, reasons=['pool_full'],
                     holders=[{'job-id':'a','workspace-conflict':False}])
        data = {'job-id':'b','state':'queued','reason':'pool_full','queue':queue}
        q.verify_queue(data,'a','b',False)
        for bad in (dict(queue, used=0), dict(queue, holders=[]), dict(queue, reasons=['workspace_busy'])):
            with self.assertRaises(q.Failure):
                q.verify_queue(dict(data, queue=bad),'a','b',False)
        with self.assertRaises(q.Failure):
            q.verify_queue(data,'a','b',True)
        with self.assertRaises(q.Failure):
            q.result({'structuredContent':{'job-id':'b'}}, conflict=True)
        with self.assertRaises(q.Failure):
            q.result({'isError':True,'content':[{'text':'{"data":{"reason":"unavailable"}}'}]}, conflict=True)


if __name__ == '__main__':
    unittest.main()
