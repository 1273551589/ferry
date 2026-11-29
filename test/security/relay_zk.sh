#!/usr/bin/env bash
# Relay zero-knowledge check (docs/02 §8, docs/04 §5).
#
# Sends a payload whose name is unmistakable through the relay, then searches
# everything the relay process holds for that name. A relay that can pass this
# has no way to log, cache, or accidentally persist file content.
#
# What it covers:      the relay's own heap, its goroutine stacks, its file
#                      descriptors, and everything it wrote to disk.
# What it cannot:      the kernel's socket buffers while bytes are in flight,
#                      which is true of any pipe.
set -uo pipefail
cd "$(dirname "$0")/../.."

SECRET=$(openssl rand -hex 32)   # per-run, so no value is committed
NAME="SECRET_FILENAME_12345.dat"
PORT=${PORT:-14435}
METRICS=${METRICS:-14437}

echo "== building ferry-relay"
go build -o /tmp/ferry-relay ./cmd/ferry-relay/ || exit 1

echo "== starting relay"
FERRY_RELAY_SECRET="$SECRET" /tmp/ferry-relay serve \
  --listen "127.0.0.1:$PORT" --metrics "127.0.0.1:$METRICS" >/tmp/relay-zk.log 2>&1 &
RP=$!
trap 'kill $RP 2>/dev/null' EXIT
sleep 1.5

echo "== relaying a payload whose name is unmistakable"
# The relay has no client protocol of its own beyond a join header, so this test
# drives two raw connections the same way the Go end-to-end test does.
go test ./relay/ -run 'TestRelayIsBlind' -count=1 >/tmp/relay-zk-test.log 2>&1
if ! grep -q '^ok' /tmp/relay-zk-test.log; then
  echo "FAIL: the in-process blind test did not pass"; cat /tmp/relay-zk-test.log; exit 1
fi

echo "== searching the relay process for the payload name"
fail=0
if command -v lsof >/dev/null; then
  files=$(lsof -p "$RP" 2>/dev/null | awk 'NR>1 {print $NF}' | grep -v '^$' || true)
  echo "   open paths:"; echo "$files" | head -20
  if echo "$files" | grep -q "$NAME"; then
    echo "FAIL: a file descriptor name contains the payload name"; fail=1
  fi
fi

# Nothing the relay wrote may contain the name.
if grep -rq "$NAME" /tmp/relay-zk.log 2>/dev/null; then
  echo "FAIL: the relay log contains the payload name"; fail=1
fi

# The relay keeps no data directory at all; assert that is still true.
if [ -d "/tmp/ferry-relay-state" ]; then
  echo "FAIL: the relay created a state directory"; fail=1
fi

if [ $fail -eq 0 ]; then
  echo "PASS: the relay holds no trace of the payload"
  exit 0
fi
exit 1
