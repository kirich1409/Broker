"""Isolated source installer checks. No GUI session or real broker involved."""
import fcntl
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest


class InstallTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root = Path(temp.name)
        self.home = root / 'home'
        self.state = self.home / '.resource-broker'
        self.state.mkdir(mode=0o700, parents=True)
        self.binary = self.home / '.local/bin/broker'
        self.manifest = self.home / '.local/share/resource-broker/installed.json'
        self.script = root / 'scripts/install.py'
        self.script.parent.mkdir()
        shutil.copyfile(Path(__file__).with_name('install.py'), self.script)
        (root / 'providers').mkdir()
        for name in ('skills/resource-broker/SKILL.md', 'examples/codex-hooks/gradle_guard.py'):
            path = root / name
            path.parent.mkdir(parents=True)
            path.write_text('fixture')
        self.source = root / 'broker'
        self.source.write_text("""#!/bin/sh
[ "$1 $2" = "service status" ] || exit 1
echo '{"running":false,"jobs":0,"leases":0}'
""")
        self.source.chmod(0o700)

    def invoke(self, action, success=True):
        env = dict(os.environ, HOME=str(self.home), TMPDIR=str(self.home))
        result = subprocess.run([sys.executable, '-B', self.script, action], env=env,
                                text=True, capture_output=True)
        self.assertNotIn('Traceback', result.stderr)
        self.assertEqual(result.returncode == 0, success, result.stderr)

    def test_profile(self):
        config = self.state / 'broker.toml'
        config.symlink_to('absent')
        self.invoke('install')
        (self.state / 'broker.sqlite').touch()
        self.invoke('install')
        for action in ('uninstall', 'uninstall'):
            self.invoke(action)
            self.assertTrue(config.is_symlink())
            self.assertTrue((self.state / 'broker.sqlite').exists())
            self.assertFalse(self.binary.exists())

    def test_busy_or_modified(self):
        self.invoke('install')
        for name in ('broker.lock', 'service.lock'):
            with (self.state / name).open('a') as lock:
                fcntl.flock(lock, fcntl.LOCK_EX)
                self.invoke('install', False)
                self.invoke('uninstall', False)
        plist = self.home / 'Library/LaunchAgents/local.resource-broker.plist'
        plist.parent.mkdir(parents=True)
        plist.write_text('custom')
        self.invoke('install', False)
        self.invoke('uninstall', False)
        plist.unlink()
        (self.state / 'broker.sqlite').touch()
        self.source.write_text("""#!/bin/sh
echo '{"running":false,"jobs":0,"leases":1}'
""")
        self.invoke('install', False)
        self.manifest.write_bytes(self.manifest.read_bytes() + b'\n')
        self.invoke('uninstall', False)
        self.assertTrue(self.binary.is_file())
        self.assertTrue(self.manifest.read_bytes().endswith(b'\n'))

    def test_old_or_missing_binary(self):
        self.source.write_text('#!/bin/sh\nexit 125\n')
        self.invoke('install')
        (self.state / 'broker.sqlite').touch()
        self.invoke('uninstall', False)
        self.binary.unlink()
        self.invoke('uninstall', False)


if __name__ == '__main__':
    unittest.main()
