#!/bin/sh
# Host install for diy-key.
#
# Clones diy-key into /opt/diy-key, builds its Python venv, creates one systemd
# instance with the project's instance manager, writes the orchestrator keys
# into that instance's diykey.env, and restarts it. The enrollment token is
# passed in DIY_ORCHESTRATOR_TOKEN, not argv.
set -eu

ORCH=""
TOKEN="${DIY_ORCHESTRATOR_TOKEN:-}"
NAME="main"
PARENT=""
CONSOLE=""
REPO="https://github.com/hutchx86/diy-key"
REF="main"
DIR="/opt/diy-key"
CA=""
ALLOW_PLAINTEXT=0
PLAIN_OVERRIDE=0

say() { printf '==> %s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

usage() {
    cat <<'EOF'
Usage: diy-key-host-install.sh --orchestrator URL --name NAME [options]

  --orchestrator URL   base URL of the orchestrator (https, or http on loopback)
  --token TOKEN        one-time enrollment token (or DIY_ORCHESTRATOR_TOKEN)
  --name NAME          diy-key instance name, 1 to 12 letters/digits/-/_
  --parent-iface IFACE macvlan parent interface
  --console HOST       Protect console address for tokenless reconnect
  --repo URL           git repository (default: https://github.com/hutchx86/diy-key)
  --ref BRANCH         git branch or tag (default: main)
  --dir PATH           checkout directory (default: /opt/diy-key)
  --ca PATH            CA bundle for a private orchestrator certificate
  --allow-plaintext    accept an http:// orchestrator (trusted lab network only)
EOF
}

while [ $# -gt 0 ]; do
    case "$1" in
        --allow-plaintext) ALLOW_PLAINTEXT=1; shift ;;
        --orchestrator) ORCH="${2:?}"; shift 2 ;;
        --token)        TOKEN="${2:?}"; shift 2 ;;
        --name)         NAME="${2:?}"; shift 2 ;;
        --parent-iface) PARENT="${2:?}"; shift 2 ;;
        --console)      CONSOLE="${2:?}"; shift 2 ;;
        --repo)         REPO="${2:?}"; shift 2 ;;
        --ref)          REF="${2:?}"; shift 2 ;;
        --dir)          DIR="${2:?}"; shift 2 ;;
        --ca)           CA="${2:?}"; shift 2 ;;
        -h|--help)      usage; exit 0 ;;
        *)              die "unknown argument: $1" ;;
    esac
done

[ "$(id -u)" -eq 0 ] || die "run as root"
[ -n "$ORCH" ] || die "--orchestrator is required"
[ -n "$TOKEN" ] || die "--token or DIY_ORCHESTRATOR_TOKEN is required"
case "$TOKEN" in diyoe_*) ;; *) die "the enrollment token must start with diyoe_" ;; esac
case "$TOKEN" in *[!A-Za-z0-9_-]*) die "the enrollment token contains unsupported characters" ;; esac
case "$NAME" in *[!A-Za-z0-9_-]*|"") die "--name must be 1 to 12 letters, digits, '-' or '_'" ;; esac
[ "${#NAME}" -le 12 ] || die "--name must be at most 12 characters"
case "$PARENT" in *[!A-Za-z0-9_.:-]*) die "--parent-iface contains unsupported characters" ;; esac
case "$CONSOLE" in *[!A-Za-z0-9.:-]*) die "--console contains unsupported characters" ;; esac
case "$DIR" in *[!A-Za-z0-9/_.:-]*) die "--dir contains unsupported characters" ;; esac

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

for cmd in git curl python3 systemctl; do
    command -v "$cmd" >/dev/null 2>&1 || die "$cmd is required"
done

if [ -d "$DIR/.git" ]; then
    say "updating $DIR"
    git -C "$DIR" fetch --depth 1 origin "$REF"
    git -C "$DIR" checkout -q FETCH_HEAD
else
    say "cloning $REPO"
    install -d -m 0755 "$(dirname "$DIR")"
    git clone --depth 1 --branch "$REF" "$REPO" "$DIR"
fi

if [ ! -x "$DIR/venv/bin/python" ]; then
    say "creating Python venv"
    python3 -m venv "$DIR/venv" || die "python3 -m venv failed; install python3-venv"
fi
say "installing diy-key"
"$DIR/venv/bin/python" -m pip install --disable-pip-version-check -e "$DIR" \
    || die "pip install failed"

say "exchanging enrollment token with $ORCH"
# The token goes to curl on stdin, so it never appears in a process listing.
RESP="$(printf '{"token":"%s"}' "$TOKEN" | curl_ca -fsS --max-time 20 -X POST "$ORCH/api/v1/enroll" \
    -H 'Content-Type: application/json' \
    --data-binary @-)" \
    || die "enrollment failed; the token may be expired or already used"

jsonstr() {
    printf '%s' "$RESP" | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p"
}
jsonnum() {
    printf '%s' "$RESP" | sed -n "s/.*\"$1\":\([0-9][0-9]*\).*/\1/p"
}
REPORT_ENDPOINT="$(jsonstr report_endpoint)"
REPORT_KEY="$(jsonstr report_key)"
CONTROL_KEY="$(jsonstr control_key)"
INTERVAL="$(jsonnum interval_seconds)"
[ -n "$REPORT_ENDPOINT" ] || die "enrollment response did not include a report endpoint"
[ -n "$REPORT_KEY" ] || die "enrollment response did not include a report key"
[ -n "$CONTROL_KEY" ] || die "enrollment response did not include a control key"
[ -n "$INTERVAL" ] || INTERVAL=30

UNIT_NAME="diy-key-instance-$NAME.service"
UNIT="/etc/systemd/system/$UNIT_NAME"
if [ ! -f "$UNIT" ]; then
    say "creating diy-key instance $NAME"
    set -- create "$NAME"
    if [ -n "$PARENT" ]; then
        set -- "$@" --parent-iface "$PARENT"
    fi
    (cd "$DIR/diykey" && "$DIR/venv/bin/python" core/instance_manager.py "$@") \
        || [ -f "$UNIT" ] || die "diy-key instance could not be created"
fi

# The unit names its EnvironmentFile. A v2 instance keeps it under
# /var/lib/diy-key; one created before v2 still points at the checkout.
ENV_FILE=""
if [ -f "$UNIT" ]; then
    ENV_FILE="$(sed -n 's/^EnvironmentFile=-*//p' "$UNIT" | head -n 1)"
fi
[ -n "$ENV_FILE" ] || ENV_FILE="/var/lib/diy-key/$NAME/diykey.env"
install -d -m 0700 "$(dirname "$ENV_FILE")"
umask 077
# diykey.env also carries the instance's own DIYKEY_* settings. Keep every line
# this installer does not own, and replace only the orchestrator keys. The old
# DIY_ORCHESTRATOR_* names are removed so v2 does not warn about them.
ENV_TMP="$ENV_FILE.tmp.$$"
{
    if [ -f "$ENV_FILE" ]; then
        if [ -n "$CONSOLE" ]; then
            grep -v -e '^DIY_ORCHESTRATOR_' -e '^DIYKEY_ORCHESTRATOR_' -e '^DIYKEY_CONSOLE_HOST=' "$ENV_FILE" || true
        else
            grep -v -e '^DIY_ORCHESTRATOR_' -e '^DIYKEY_ORCHESTRATOR_' "$ENV_FILE" || true
        fi
    fi
    printf 'DIYKEY_ORCHESTRATOR_ENDPOINT=%s\n' "$REPORT_ENDPOINT"
    printf 'DIYKEY_ORCHESTRATOR_KEY=%s\n' "$REPORT_KEY"
    printf 'DIYKEY_ORCHESTRATOR_CONTROL_KEY=%s\n' "$CONTROL_KEY"
    printf 'DIYKEY_ORCHESTRATOR_INTERVAL=%s\n' "$INTERVAL"
    if [ -n "$CA" ]; then
        printf 'DIYKEY_ORCHESTRATOR_CA=%s\n' "$CA"
    fi
    if [ "$PLAIN_OVERRIDE" -eq 1 ]; then
        printf 'DIYKEY_ORCHESTRATOR_ALLOW_HTTP=1\n'
    fi
    if [ -n "$CONSOLE" ]; then
        printf 'DIYKEY_CONSOLE_HOST=%s\n' "$CONSOLE"
    fi
} > "$ENV_TMP"
chmod 0600 "$ENV_TMP"
mv -f "$ENV_TMP" "$ENV_FILE"
say "wrote orchestrator keys to $ENV_FILE (0600)"

systemctl daemon-reload
systemctl restart "$UNIT_NAME" || die "diy-key instance failed to restart"
printf '\n'
say "diy-key instance '$NAME' is installed and enrolled"
printf '    unit   : %s\n' "$UNIT_NAME"
printf '    note   : PostgreSQL/pgvector and optional models are separate setup\n'
