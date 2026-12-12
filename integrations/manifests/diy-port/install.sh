#!/bin/sh
# diy-orchestrator quick install for diy-port.
#
# Exchanges a one-time enrollment token for the orchestrator keys, installs
# diy-port from git, writes the keys to /etc/diy-port/orchestrator.env (0600)
# and restarts the instance. The keys are never printed.
set -eu

ORCH=""
TOKEN="${DIY_ORCHESTRATOR_TOKEN:-}"
CONSOLE=""
NAME="main"
PARENT=""
ACCEL="auto"
REPO="https://github.com/hutchx86/diy-port"
REF="main"
DIR="/opt/diy-port"
CA=""
ALLOW_PLAINTEXT=0
PLAIN_OVERRIDE=0

say() { printf '==> %s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

usage() {
    cat <<'EOF'
Usage: diy-port-quick-install.sh --orchestrator URL --token TOKEN --console HOST [options]

  --orchestrator URL   base URL of the orchestrator (https, or http on loopback)
  --token TOKEN        one-time enrollment token (or DIY_ORCHESTRATOR_TOKEN)
  --console HOST[:PORT] UniFi Protect console address
  --name NAME          instance name, 1 to 12 letters/digits/-/_ (default: main)
  --parent-iface IFACE macvlan parent interface
  --accel BACKEND      auto|rknn|edgetpu|openvino|cpu|none (default: auto)
  --repo URL           git repository (default: https://github.com/hutchx86/diy-port)
  --ref BRANCH         git branch or tag (default: main)
  --dir PATH           checkout directory (default: /opt/diy-port)
  --ca PATH            CA bundle for a private orchestrator certificate
  --allow-plaintext    accept an http:// orchestrator (trusted lab network only)
  -h, --help
EOF
}

while [ $# -gt 0 ]; do
    case "$1" in
        --allow-plaintext) ALLOW_PLAINTEXT=1; shift ;;
        --orchestrator) ORCH="${2:?}"; shift 2 ;;
        --token)        TOKEN="${2:?}"; shift 2 ;;
        --console)      CONSOLE="${2:?}"; shift 2 ;;
        --name)         NAME="${2:?}"; shift 2 ;;
        --parent-iface) PARENT="${2:?}"; shift 2 ;;
        --accel)        ACCEL="${2:?}"; shift 2 ;;
        --repo)         REPO="${2:?}"; shift 2 ;;
        --ref)          REF="${2:?}"; shift 2 ;;
        --dir)          DIR="${2:?}"; shift 2 ;;
        --ca)           CA="${2:?}"; shift 2 ;;
        -h|--help)      usage; exit 0 ;;
        *)              die "unknown argument: $1 (see --help)" ;;
    esac
done

[ "$(id -u)" -eq 0 ] || die "run as root: sudo sh -s -- ..."
[ -n "$ORCH" ] || die "--orchestrator is required"
[ -n "$TOKEN" ] || die "--token or DIY_ORCHESTRATOR_TOKEN is required"
case "$TOKEN" in diyoe_*) ;; *) die "the enrollment token must start with diyoe_" ;; esac
case "$TOKEN" in *[!A-Za-z0-9_-]*) die "the enrollment token contains unsupported characters" ;; esac
[ -n "$CONSOLE" ] || die "--console is required"
case "$CONSOLE" in *[!A-Za-z0-9.:-]*) die "--console contains unsupported characters" ;; esac
case "$PARENT" in *[!A-Za-z0-9_.:-]*) die "--parent-iface contains unsupported characters" ;; esac
case "$ACCEL" in auto|rknn|edgetpu|openvino|cpu|none) ;; *) die "invalid --accel '$ACCEL'" ;; esac
case "$NAME" in *[!A-Za-z0-9_-]*|"") die "--name must be 1 to 12 letters, digits, '-' or '_'" ;; esac
[ "${#NAME}" -le 12 ] || die "--name must be at most 12 characters"

plaintext_allowed() {
    case "$1" in
        localhost|127.*|10.*|192.168.*) return 0 ;;
        172.1[6-9].*|172.2[0-9].*|172.3[01].*) return 0 ;;
        100.6[4-9].*|100.[7-9][0-9].*|100.1[01][0-9].*|100.12[0-7].*) return 0 ;;
        *) return 1 ;;
    esac
}
url_host() {
    h=${1#*://}
    h=${h%%/*}
    h=${h%%:*}
    printf '%s' "$h"
}
case "$ORCH" in
    https://*) ;;
    http://*)
        host=$(url_host "$ORCH")
        if plaintext_allowed "$host"; then
            warn "plaintext HTTP on private address $host"
        else
            [ "$ALLOW_PLAINTEXT" -eq 1 ] || die "http orchestrator is only accepted on a private address; --allow-plaintext is for a trusted lab network only"
            PLAIN_OVERRIDE=1
            warn "plaintext HTTP to $ORCH: keys and installers can be intercepted on the network"
        fi ;;
    *) die "orchestrator URL must be https" ;;
esac
ORCH="${ORCH%/}"
curl_ca() {
    if [ -n "$CA" ]; then
        curl --cacert "$CA" "$@"
    else
        curl "$@"
    fi
}

jsonstr() {
    printf '%s' "$RESP" | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p"
}
jsonnum() {
    printf '%s' "$RESP" | sed -n "s/.*\"$1\":\([0-9][0-9]*\).*/\1/p"
}

say "exchanging enrollment token with $ORCH"
# The token goes to curl on stdin, so it never appears in a process listing.
RESP="$(printf '{"token":"%s"}' "$TOKEN" | curl_ca -fsS --max-time 20 -X POST "$ORCH/api/v1/enroll" \
    -H 'Content-Type: application/json' \
    --data-binary @-)" \
    || die "enrollment failed; the token may be expired or already used"

REPORT_ENDPOINT="$(jsonstr report_endpoint)"
COMMANDS_ENDPOINT="$(jsonstr commands_endpoint)"
REPORT_KEY="$(jsonstr report_key)"
CONTROL_KEY="$(jsonstr control_key)"
INTERVAL="$(jsonnum interval_seconds)"
[ -n "$REPORT_ENDPOINT" ] || die "orchestrator response did not include a report endpoint"
[ -n "$COMMANDS_ENDPOINT" ] || die "orchestrator response did not include a commands endpoint"
[ -n "$REPORT_KEY" ] || die "orchestrator response did not include a report key"
[ -n "$CONTROL_KEY" ] || die "orchestrator response did not include a control key"
[ -n "$INTERVAL" ] || INTERVAL=30

ENV_DIR=/etc/diy-port
ENV_FILE="$ENV_DIR/orchestrator-$NAME.env"
umask 077
install -d -m 0700 "$ENV_DIR"
{
    printf 'DIYPORT_ORCHESTRATOR_ENDPOINT=%s\n' "$REPORT_ENDPOINT"
    printf 'DIYPORT_ORCHESTRATOR_COMMANDS_ENDPOINT=%s\n' "$COMMANDS_ENDPOINT"
    printf 'DIYPORT_ORCHESTRATOR_KEY=%s\n' "$REPORT_KEY"
    printf 'DIYPORT_ORCHESTRATOR_CONTROL_KEY=%s\n' "$CONTROL_KEY"
    printf 'DIYPORT_ORCHESTRATOR_INTERVAL=%s\n' "$INTERVAL"
    if [ -n "$CA" ]; then
        printf 'DIYPORT_ORCHESTRATOR_CA=%s\n' "$CA"
    fi
    if [ "$PLAIN_OVERRIDE" -eq 1 ]; then
        printf 'DIYPORT_ORCHESTRATOR_ALLOW_HTTP=1\n'
    fi
} > "$ENV_FILE"
chmod 0600 "$ENV_FILE"
say "wrote orchestrator keys to $ENV_FILE (0600)"

command -v git >/dev/null 2>&1 || die "git is required; install git and re-run with a fresh token"
if [ -d "$DIR/.git" ]; then
    say "updating $DIR"
    git -C "$DIR" fetch --depth 1 origin "$REF"
    git -C "$DIR" checkout -q FETCH_HEAD
else
    say "cloning $REPO"
    install -d -m 0755 "$(dirname "$DIR")"
    git clone --depth 1 --branch "$REF" "$REPO" "$DIR"
fi

set -- --console "$CONSOLE" --name "$NAME" --accel "$ACCEL"
if [ -n "$PARENT" ]; then
    set -- "$@" --parent-iface "$PARENT"
fi
say "installing diy-port"
bash "$DIR/scripts/install.sh" "$@"

UNIT="aiport-instance-$NAME.service"
DROPIN_DIR="/etc/systemd/system/$UNIT.d"
install -d -m 0755 "$DROPIN_DIR"
cat > "$DROPIN_DIR/10-orchestrator.conf" <<EOF
[Service]
EnvironmentFile=-$ENV_FILE
EOF
systemctl daemon-reload
systemctl restart "$UNIT"

printf '\n'
say "diy-port instance '$NAME' is installed and enrolled"
printf '    keys   : %s (root only)\n' "$ENV_FILE"
printf '    unit   : %s\n' "$UNIT"
printf '    next   : adopt the AI Port in Protect, then pair a camera\n'
printf '    note   : the keys are never printed; keep this host'\''s state\n'
