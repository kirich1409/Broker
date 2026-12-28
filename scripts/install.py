"""Per-user macOS installation. Never remove the profile or replace local edits."""
import argparse
from contextlib import ExitStack
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

root = Path(__file__).resolve().parents[1]
home = Path.home()
state = home/'.resource-broker'
binary = home/'.local/bin/broker'
share = home/'.local/share/resource-broker'
manifest = share/'installed.json'
label = 'local.resource-broker'
plist = home/'Library/LaunchAgents'/(label+'.plist')


def write(path, data, mode=0o600):
    path.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as out:
        out.write(data)
    os.chmod(out.name, mode)
    os.replace(out.name, path)


def digest(data):
    return hashlib.sha256(data).hexdigest()


def install(remove=False):
    if remove and not os.path.lexists(manifest):
        return
    files = {binary: root/'broker',
             share/'gradle_guard.py': root/'examples/codex-hooks/gradle_guard.py'}
    for path in (root/'providers').iterdir():
        if path.suffix in ('.py', '.cjs'):
            files[share/'providers'/path.name] = path
    old = {}
    detached = False
    if os.path.lexists(manifest):
        if manifest.is_symlink() or not manifest.is_file():
            raise SystemExit('Expected a regular installation manifest.')
        raw = manifest.read_bytes()
        old = json.loads(raw)
        # Older manifests included the global skill. Leave the client file
        # untouched, including on uninstall. Never transfer it to setup.
        legacy_skill = str(home/'.agents/skills/resource-broker/SKILL.md')
        if (not isinstance(old, dict) or raw != json.dumps(old, indent=2).encode()
                or str(binary) not in old or any((Path(path) not in files and path != legacy_skill)
                or not isinstance(d, str) or not re.fullmatch('[a-f0-9]{64}', d) for path, d in old.items())):
            raise SystemExit('Unrecognized or edited installation manifest.')
        detached = old.pop(legacy_skill, None) is not None
    for dest in files:
        if dest.is_symlink() or (dest.exists() and digest(dest.read_bytes()) != old.get(str(dest))):
            raise SystemExit(f'Unmanaged or edited file: {dest}')
    with ExitStack() as locks:
        if not remove:
            state.mkdir(mode=0o700, exist_ok=True)
        if state.is_symlink() or (state.exists() and (state.stat().st_uid != os.getuid() or state.stat().st_mode & 0o077)):
            raise SystemExit('Expected a private profile directory (0700).')

        def lock(name):
            fd = os.open(state/name, os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
            locks.callback(os.close, fd)
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                raise SystemExit('Broker or service operation still running.')

        if state.exists():
            lock('service.lock')
        if any(os.path.lexists(p) for p in (plist, state/'launchagent.json', state/'broker.sock')):
            raise SystemExit('Stop the broker and disable autostart before updating or uninstalling.')
        if os.path.lexists(state/'broker.sqlite'):
            cli = binary if remove else root/'broker'
            if not cli.is_file():
                raise SystemExit('Need an installed broker with service status to check the profile.')
            result = subprocess.run([str(cli), 'service', 'status'], capture_output=True)
            if result.returncode:
                raise SystemExit('Cannot check the stopped profile. Verify CLI support for service status and SQLite compatibility.')
            status = json.loads(result.stdout)
            if status['running'] or status['jobs'] or status['leases']:
                raise SystemExit('Recover and finish outstanding work before updating or uninstalling.')
        if state.exists():
            lock('broker.lock')
        replace(files, old, remove)
        if detached:
            print('Legacy resource-broker skill left unmanaged. Review SKILL.md manually. '
                  'It may still refer to the broker after uninstall.', file=sys.stderr)


def replace(files, old, remove):
    if remove:
        for path in files:
            if str(path) in old:
                path.unlink(missing_ok=True)
        manifest.unlink(missing_ok=True)
        return
    profile = state/'broker.toml'
    if not os.path.lexists(profile):
        write(profile, b'[pools.compute]\ncapacity = 1\n\n[workloads.build]\npool = "compute"\n')
    new = {}
    for dest, src in files.items():
        data = src.read_bytes()
        write(dest, data, 0o755 if dest == binary else 0o600)
        new[str(dest)] = digest(data)
    write(manifest, json.dumps(new, indent=2).encode())
    print(binary, profile, sep='\n')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action',choices=['install','uninstall','enable','disable'])
    action = parser.parse_args().action
    try:
        if action in ('install','uninstall'):
            install(action=='uninstall')
        else:
            raise SystemExit(subprocess.call([str(binary), 'service', action]))
    except (OSError, ValueError, KeyError) as err:
        raise SystemExit(f'Installation failed: {err}')
