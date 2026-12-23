"""Per-user macOS installation. Never remove the profile or replace local edits."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import plistlib
import subprocess
import tempfile

root = Path(__file__).resolve().parents[1]
home = Path.home()
state = home/'.resource-broker'
binary = home/'.local/bin/broker'
share = home/'.local/share/resource-broker'
manifest = share/'installed.json'
label = 'local.resource-broker'
plist = home/'Library/LaunchAgents'/(label+'.plist')
domain = f'gui/{os.getuid()}'
service = domain+'/'+label


def write(path, data, mode=0o600):
    path.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as out:
        out.write(data)
    os.chmod(out.name, mode)
    os.replace(out.name, path)


def digest(data):
    return hashlib.sha256(data).hexdigest()


def install(remove=False):
    if (state/'broker.sock').exists():
        raise SystemExit('Stop broker serve before updating or uninstalling.')
    if remove and plist.exists():
        raise SystemExit('Disable autostart before uninstalling.')
    files = {binary: root/'broker',
             home/'.agents/skills/resource-broker/SKILL.md': root/'skills/resource-broker/SKILL.md',
             share/'gradle_guard.py': root/'examples/codex-hooks/gradle_guard.py'}
    for path in (root/'providers').iterdir():
        if path.suffix in ('.py', '.cjs'):
            files[share/'providers'/path.name] = path
    old = json.loads(manifest.read_text()) if manifest.exists() else {}
    for dest in files:
        if dest.is_symlink() or (dest.exists() and digest(dest.read_bytes()) != old.get(str(dest))):
            raise SystemExit(f'Unmanaged or edited file: {dest}')
    if remove:
        for path in files:
            if str(path) in old:
                path.unlink(missing_ok=True)
        manifest.unlink(missing_ok=True)
        return
    state.mkdir(mode=0o700, exist_ok=True)
    profile = state/'broker.toml'
    if not profile.exists():
        write(profile, b'[pools.compute]\ncapacity = 1\n\n[workloads.build]\npool = "compute"\n')
    new = {}
    for dest, src in files.items():
        data = src.read_bytes()
        write(dest, data, 0o755 if dest == binary else 0o600)
        new[str(dest)] = digest(data)
    write(manifest, json.dumps(new, indent=2).encode())
    print(binary, profile, sep='\n')


def autostart(enable):
    if plist.exists():
        existing = plistlib.loads(plist.read_bytes())
        if existing.get('ProgramArguments') != [str(binary), 'serve']:
            raise SystemExit(f'Unmanaged file: {plist}')
    loaded = subprocess.run(['launchctl','print',service], capture_output=True).returncode == 0
    if not enable:
        if loaded and plist.exists():
            subprocess.run(['launchctl','bootout',service], check=True)
        plist.unlink(missing_ok=True)
        return
    if loaded:
        if not plist.exists():
            raise SystemExit('Service label already in use')
        return
    if not binary.exists() or (state/'broker.sock').exists():
        raise SystemExit('Install broker and stop any manual instance first.')
    paths = [home/'.local/bin', '/opt/homebrew/bin', '/usr/local/bin', '/usr/bin', '/bin', '/usr/sbin', '/sbin']
    env = {k: os.environ[k] for k in ('JAVA_HOME','ANDROID_HOME','ANDROID_SDK_ROOT','GRADLE_USER_HOME') if os.environ.get(k)}
    if 'JAVA_HOME' in env:
        paths.insert(0, Path(env['JAVA_HOME'])/'bin')
    sdk = env.get('ANDROID_HOME') or env.get('ANDROID_SDK_ROOT')
    if sdk:
        paths += [Path(sdk)/'platform-tools', Path(sdk)/'emulator']
    env['PATH'] = ':'.join(map(str, paths))
    spec = dict(Label=label, ProgramArguments=[str(binary),'serve'],
                WorkingDirectory=str(state), EnvironmentVariables=env,
                RunAtLoad=True, KeepAlive=dict(SuccessfulExit=False),
                ThrottleInterval=10, StandardErrorPath=str(state/'launchd.stderr.log'))
    write(plist, plistlib.dumps(spec))
    subprocess.run(['launchctl','bootstrap',domain,str(plist)], check=True)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action',choices=['install','uninstall','enable','disable'])
    action = parser.parse_args().action
    if action in ('install','uninstall'):
        install(action=='uninstall')
    else:
        autostart(action=='enable')
