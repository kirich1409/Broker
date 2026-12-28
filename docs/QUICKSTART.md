# Resource Broker for macOS

[Русское руководство](USER_GUIDE.md) · [API reference in Russian](API.md) · [Report a problem](https://github.com/kirich1409/Broker/issues)

Run builds from multiple trusted agents through one local queue. This guide targets the source tree on `main`. The current scheduler uses slots and locks the build directory. It does not enforce a RAM limit. The [Homebrew formula](HOMEBREW.md) awaits a signed public archive. Automatic client setup is planned.

## Try two builds

Install Go 1.25 or later and Xcode Command Line Tools on macOS. Leave cgo enabled. The example uses a temporary profile and requires no API keys or devices.

```sh
git clone https://github.com/kirich1409/Broker.git
cd Broker
make build
STATE=$(mktemp -d /tmp/broker.XXXXXXXX)
echo "$STATE"
./broker serve --state-dir "$STATE"
```

Open another terminal in the same repository. Replace the first line with the directory printed above.

```sh
STATE=/tmp/broker.XXXXXXXX
./broker capabilities --state-dir "$STATE"
A=$(./broker submit build --state-dir "$STATE" --root "$PWD" -- /bin/sleep 5)
B=$(./broker submit build --state-dir "$STATE" --root "$PWD" -- /bin/echo ready)
./broker status "$B" --state-dir "$STATE" --json
./broker wait "$A" --state-dir "$STATE" --timeout 10s --json
./broker wait "$B" --state-dir "$STATE" --timeout 10s --json
./broker logs "$B" --state-dir "$STATE" --stream stdout
```

The second build waits until the first releases the directory. While it is queued, `status` and `wait` show [queue positions, blocking jobs and a wait estimate](API.md#ожидание-команды). The holder with `workspace-conflict=true` has the first job’s ID. An estimate may be unavailable, especially after a restart. Positions do not guarantee start order. Look for `succeeded` and the output `ready`. If a wait times out, repeat it with the same ID. Stop the temporary coordinator with Ctrl+C after both commands finish.

## Use it with your agents

With Python 3 available, run `make install` and `make enable` from the repository. This installs the CLI, providers, hook script and agent skill, then starts a per-user LaunchAgent. Check `"$HOME/.local/bin/broker" capabilities`. Use the default profile for all clients. Start `"$HOME/.local/bin/broker" web` to see the queue. Keep the local access link private.

Merge the following into `~/.codex/config.toml`, replacing the path with the output of `echo "$HOME/.local/bin/broker"`.

```toml
[mcp_servers.resource_broker]
command = "/absolute/path/to/broker"
args = ["mcp", "--observe-only"]
```

Restart the client and ask it to call `capabilities`. Remove `--observe-only` only for trusted clients that need to run commands and write files with your permissions. Ask agents to submit builds through the broker. Direct shell commands bypass the queue. See the [client examples](../README.md#подключить-агента).

## Maintenance

If a client cannot connect, check that it uses the same profile and account as the coordinator. For LaunchAgent errors, inspect `~/.resource-broker/launchd.stderr.log` locally. Keep logs, credentials, paths and device details out of public reports.

Wait for jobs and leases to finish before running `make disable`. Back up the stopped profile at `~/.resource-broker`. To upgrade, use the new source version and run `make install && make enable`. To uninstall, remove the broker entries from your clients and hooks, then run `make uninstall`. The profile and history remain on disk.

For [VM leases with UTM](VM.md), configure the provider and run `broker vm list`. Each VM requires explicit permission.
