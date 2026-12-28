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

With Python 3 available, run `make install` and `make enable` from the repository. This installs the CLI, providers and a hook script, then starts a per-user LaunchAgent. Client configuration and skills require a separate choice. An upgrade or uninstall from an old manifest leaves its global skill unmanaged. Review `~/.agents/skills/resource-broker/SKILL.md` manually as it may still refer to the broker after uninstall.

Preview one integration at a time using the stable CLI path.

```sh
rb="$HOME/.local/bin/broker"
"$rb" setup list
"$rb" setup codex --user --mcp
"$rb" setup opencode --user --mcp
"$rb" setup shared --project "$PWD" --skill
"$rb" setup codex --project "$PWD" --hook
```

Review the scope, paths and permissions. Repeat a selected command with the printed `--apply SHA256`. Use `--project "$PWD"` from the project root instead of `--user` for project settings. Review absolute paths before committing project files. Keep private backups in `~/.local/state/resource-broker/setup` out of source control. The shared skill serves both clients. The Codex hook requires Python 3 and your trust decision. A user-wide hook runs its Gradle check only in projects with the project skill.

Restart the client and ask it to call `capabilities`. MCP defaults to observation. Use `--full-access` only for trusted clients that need permission to run commands and write files, including outside the configured project. To remove an integration or switch permissions, repeat the original selection with `--undo`, omit `--full-access` and confirm the new preview. Resolve manual edits before proceeding. See the [client examples](../README.md#подключить-агента).

[Claude Code and Cursor CLI](CLAUDE_CURSOR.md) use manual MCP configuration. Check the coordinator separately with `broker capabilities` using the same profile. A connected stdio adapter can still report a healthy connection when the coordinator is offline.

## Preview a profile

After `make install`, try `"$HOME/.local/bin/broker" init xcode`. The default action prints the complete proposed TOML. Choose `minimal` (default), `gradle-android`, `xcode` or `node-playwright`. Each uses one shared build slot unless you set `--capacity`. ADB is disabled unless you explicitly pass `--serial`. Keep that output private.

Review the file locally. To apply, stop the coordinator and repeat with `--apply`. To **replace the whole existing file**, also pass `--replace` with its exact SHA-256 shown in the preview. Keep the private backup in the profile directory. Never redirect output into the active file. Restart the coordinator to load providers. The command does not install dependencies, contact devices or configure clients. See [provider paths and requirements](USER_GUIDE.md#провайдеры-и-окружение).

## Manage the installed CLI

Use the stable absolute path to the executable. For a source installation set `rb="$HOME/.local/bin/broker"`. For Homebrew after publication use `rb="$(brew --prefix)/opt/resource-broker/bin/broker"`. Service commands need no source tree, Go, Python or root privileges.

- Use `"$rb" service start` to run in the background, `"$rb" service status` to inspect JSON and `"$rb" service stop` to stop without changing login settings. A foreground `serve` uses the same profile.
- Stop the manual process before `"$rb" service enable`. This starts a per-user LaunchAgent now and on login. A quick restart may take about ten seconds. After logging in again check that `running`, `enabled` and `loaded` are true and run `"$rb" capabilities`.
- Use `"$rb" service disable` to stop the agent and remove its login entry. A busy broker refuses shutdown while jobs or lease requests are queued, running or awaiting cleanup.

## Maintenance

Run `broker doctor` or `broker doctor --state-dir "$STATE" --json` with the same executable and profile as your clients. This passive check works even when the server is stopped. It does not launch providers or agents, refresh devices or edit files. Exit 1 indicates a core problem such as a missing socket. Optional integrations can produce warnings with exit 0. See the [diagnostic codes](API.md#диагностика).

If a client cannot connect, check that it uses the same profile and account as the coordinator. For LaunchAgent errors, inspect `~/.resource-broker/launchd.stderr.log` locally. Keep logs, credentials, paths and device details out of public reports.

Pause clients, finish work and disable the agent or stop the manual process. Check that `running`, `enabled` and `loaded` are false and both `jobs` and `leases` are zero. Keep a private copy of the entire stopped profile including its database. Use `umask 077`, then `backup=$(mktemp -d "$HOME/.rb-backup.XXXXXXXX") && cp -pR "$HOME/.resource-broker" "$backup/profile"`.

For source upgrades use the new source version and run `make install && make enable`. For [archives and Homebrew](SERVICE.md#обновление-и-откат), keep the previous verified package and use a stable path to change versions. Check `version --json` and `service status` before restarting. A direct rollback requires a compatible database schema. Never open a newer database with an older writer. Restoring a pre-migration backup loses subsequent changes. To uninstall a source installation, remove the broker entries from your clients and hooks, then run `make uninstall` while stopped and disabled. The profile and history remain on disk.

For [VM leases with UTM](VM.md), configure the provider and run `broker vm list`. Each VM requires explicit permission.
