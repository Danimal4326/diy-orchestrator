#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
# Fork-only: start a built image with a throwaway state dir and check it serves and loads its
# integrations. Usage: deploy/docker/fork-smoke-test.sh <image> [docker|podman]
set -eu
image=$1
engine=${2:-docker}
port=18095
name=diy-orchestrator-smoke-$$
$engine run -d --name "$name" -p "127.0.0.1:$port:8095" \
    -e DIY_ORCH_LISTEN=0.0.0.0:8095 -e DIY_ORCH_PUBLIC_URL="http://127.0.0.1:$port" \
    -e DIY_ORCH_PROTOCOL=http -e DIY_ORCH_STATE_DIR=/tmp/state "$image" >/dev/null
trap '$engine rm -f "$name" >/dev/null 2>&1 || true' EXIT
ok=""
for _ in $(seq 1 30); do
    if curl -fsS "http://127.0.0.1:$port/healthz" >/dev/null 2>&1; then ok=1; break; fi
    sleep 1
done
logs=$($engine logs "$name" 2>&1)
echo "$logs" | sed -E 's/(setup code )[^ ]+/\1<redacted>/'
[ -n "$ok" ] || { echo "smoke test failed: /healthz never answered" >&2; exit 1; }
code=$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$port/")
[ "$code" = 302 ] || { echo "smoke test failed: GET / returned $code, expected 302 to setup" >&2; exit 1; }
for want in "auth=setup-required" "integration diy-port plugin: started" "integration diy-key plugin: started"; do
    echo "$logs" | grep -qF "$want" || { echo "smoke test failed: no '$want' in the log" >&2; exit 1; }
done
echo "smoke test passed: $image"
