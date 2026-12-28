#!/bin/sh
# Run only after authenticating the archive against a trusted digest.
# The controlling shell runs outside the sandbox. Inside it, only broker
# and the single test payload may execute.
set -eu
[ "$#" -eq 2 ] || { echo "usage: smoke.sh VERSION COMMIT" >&2; exit 2; }
version=$1
commit=$2
umask 077
bin=$(cd "$(dirname "$0")" && pwd -P)/broker
tmp=$(/usr/bin/mktemp -d /private/tmp/rb-smoke.XXXXXXXX)
pid=
cleanup() {
  if [ -n "$pid" ]; then
    kill -TERM "$pid" 2>/dev/null || :
    wait "$pid" 2>/dev/null || :
  fi
  /bin/rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 1' INT TERM
cd "$tmp"
mkdir home empty work
policy='(version 1)
(allow default)
(deny process-exec)
(allow process-exec (literal (param "BIN")) (literal "/bin/echo"))
(deny file-read*
  (subpath (param "SOURCE")) (subpath (param "TOOLCHAIN"))
  (subpath "/Library/Developer") (subpath "/usr/local")
  (subpath "/opt/homebrew") (regex #"^/Applications/Xcode[^/]*[.]app"))'
isolated() {
  exec /usr/bin/env -i HOME="$tmp/home" TMPDIR="$tmp" PATH="$tmp/empty" \
    /usr/bin/sandbox-exec -D "BIN=$bin" -D "SOURCE=${BROKER_SOURCE:-$tmp/empty}" \
    -D "TOOLCHAIN=${GOROOT:-$tmp/empty}" -p "$policy" "$bin" "$@"
}
[ "$(isolated --version)" = "broker $version ($commit)" ]
[ "$(isolated version --json)" = "{\"version\":\"$version\",\"commit\":\"$commit\"}" ]
[ ! -e "$tmp/home/.resource-broker" ]
isolated serve --state-dir "$tmp/state" &
pid=$!
i=0
while [ ! -S "$tmp/state/broker.sock" ]; do
  kill -0 "$pid"
  i=$((i + 1))
  [ "$i" -lt 100 ] || exit 1
  sleep .1
done
(isolated capabilities --state-dir "$tmp/state") >/dev/null
[ "$(isolated run build --root "$tmp/work" --state-dir "$tmp/state" --timeout 5s -- /bin/echo ready 2>run.log)" = ready ]
kill -TERM "$pid"
wait "$pid"
pid=
echo "Archive smoke OK"
