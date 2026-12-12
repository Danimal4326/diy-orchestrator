#!/bin/sh
# Build and run the local dev orchestrator as a restartable Docker container.
# The container uses host networking and the existing build/config/state paths.
# Usage: scripts/deploy-live-docker.sh [TAG]
set -eu

ROOT="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
BUILD="$(CDPATH= cd -- "$ROOT/.." && pwd)/build"
TAG="${1:-$(git -C "$ROOT" rev-parse --short HEAD)}"
CONFIG="${DIY_ORCH_CONFIG:-$BUILD/orchestrator.env}"
STATE="${DIY_ORCH_STATE:-$HOME/.local/state/diy-orchestrator/live}"
NAME="diy-orchestrator-live"

[ -f "$CONFIG" ] || { echo "deploy: missing config $CONFIG" >&2; exit 2; }
mkdir -p "$STATE"

docker build -f "$ROOT/deploy/docker/Dockerfile" -t "diy-orchestrator:$TAG" "$ROOT"
docker rm -f "$NAME" >/dev/null 2>&1 || true
docker run -d --name "$NAME" --restart unless-stopped --network host \
    --user "$(id -u):$(id -g)" \
    -e HOME=/tmp \
    -e DIY_ORCH_CONFIG="$CONFIG" \
    -v "$BUILD:$BUILD:ro" \
    -v "$STATE:$STATE" \
    "diy-orchestrator:$TAG"

echo "deploy: $NAME image=diy-orchestrator:$TAG config=$CONFIG state=$STATE"
