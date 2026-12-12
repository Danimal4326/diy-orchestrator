#!/bin/sh
# Host install for diy-sdwan as a full WireGuard hub.
#
# Builds sdwand, starts it with -manage-hub-wg on an empty inventory, and
# exposes the web UI on loopback with local password auth. Hub firewall
# enforcement is left off; enable it deliberately after reviewing the rules.
set -eu

ORCH=""
TOKEN="${DIY_ORCHESTRATOR_TOKEN:-}"
NAME="main"
REPO="https://github.com/hutchx86/diy-sdwan"
REF="main"
DIR="/opt/sdwan"
CA=""
ALLOW_PLAINTEXT=0

say() { printf '==> %s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

while [ $# -gt 0 ]; do
    case "$1" in
        --allow-plaintext) ALLOW_PLAINTEXT=1; shift ;;
        --orchestrator) ORCH="${2:?}"; shift 2 ;;
        --token)        TOKEN="${2:?}"; shift 2 ;;
        --name)         NAME="${2:?}"; shift 2 ;;
        --repo)         REPO="${2:?}"; shift 2 ;;
        --ref)          REF="${2:?}"; shift 2 ;;
        --dir)          DIR="${2:?}"; shift 2 ;;
        --ca)           CA="${2:?}"; shift 2 ;;
        *)              die "unknown argument: $1" ;;
    esac
done

[ "$(id -u)" -eq 0 ] || die "run as root"
[ -n "$ORCH" ] || die "--orchestrator is required"
[ -n "$TOKEN" ] || die "--token or DIY_ORCHESTRATOR_TOKEN is required"
case "$TOKEN" in diyoe_*) ;; *) die "the enrollment token must start with diyoe_" ;; esac
case "$TOKEN" in *[!A-Za-z0-9_-]*) die "the enrollment token contains unsupported characters" ;; esac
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
PLAIN_POLICY=""
case "$ORCH" in
    https://*) ;;
    http://*)
        host=$(url_host "$ORCH")
        if plaintext_allowed "$host"; then
            PLAIN_POLICY=private
            warn "plaintext HTTP on private address $host"
        else
            [ "$ALLOW_PLAINTEXT" -eq 1 ] || die "http orchestrator is only accepted on a private address; --allow-plaintext is for a trusted lab network only"
            PLAIN_POLICY=any
            warn "plaintext HTTP to $ORCH: keys and installers can be intercepted on the network"
        fi ;;
    *) die "orchestrator URL must be https" ;;
esac
curl_ca() {
    if [ -n "$CA" ]; then
        curl --cacert "$CA" "$@"
    else
        curl "$@"
    fi
}

for cmd in git go curl systemctl wg wg-quick; do
    command -v "$cmd" >/dev/null 2>&1 || die "$cmd is required; install wireguard-tools and Go"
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

say "building sdwand"
(cd "$DIR" && CGO_ENABLED=0 go build -trimpath -o /usr/local/bin/sdwand ./cmd/sdwand) \
    || die "sdwand build failed"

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

install -d -m 0755 /etc/sdwand /etc/wireguard
install -d -m 0700 /var/lib/sdwand
umask 077
SESSION_KEY="$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
PASSWORD="$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')"
printf '%s\n' "$PASSWORD" | /usr/local/bin/sdwand -password-file /etc/sdwand/passwd.json set-password admin \
    || die "could not set the web UI password"
printf '%s\n' "$PASSWORD" > /etc/sdwand/web-password
chmod 0600 /etc/sdwand/web-password

cat > /etc/sdwand/env <<EOF
DIYSDWAN_ORCHESTRATOR_ENDPOINT=$REPORT_ENDPOINT
DIYSDWAN_ORCHESTRATOR_KEY=$REPORT_KEY
DIYSDWAN_ORCHESTRATOR_CONTROL_KEY=$CONTROL_KEY
DIYSDWAN_ORCHESTRATOR_INTERVAL=$INTERVAL
SESSION_KEY=$SESSION_KEY
EOF
if [ -n "$CA" ]; then
    printf 'DIYSDWAN_ORCHESTRATOR_CA=%s\n' "$CA" >> /etc/sdwand/env
fi
if [ -n "$PLAIN_POLICY" ]; then
    printf 'DIYSDWAN_ORCHESTRATOR_ALLOW_HTTP=%s\n' "$PLAIN_POLICY" >> /etc/sdwand/env
fi
chmod 0600 /etc/sdwand/env

cat > /etc/systemd/system/sdwand.service <<'EOF'
[Unit]
Description=diy-sdwan WireGuard hub
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/local/bin/sdwand -inventory /etc/sdwand/sites.json -sync-interval 5m -manage-hub-wg -web-addr 127.0.0.1:8080 -auth-mode password -password-file /etc/sdwand/passwd.json serve
EnvironmentFile=/etc/sdwand/env
Restart=on-failure
RestartSec=5
StateDirectory=sdwand
ConfigurationDirectory=sdwand
ReadWritePaths=/etc/sdwand /etc/wireguard /etc/sysctl.d

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
systemctl enable sdwand.service || die "could not enable sdwand.service"
systemctl restart sdwand.service || die "sdwand failed to start"
systemctl is-active --quiet sdwand.service || die "sdwand is not active after start"
printf '\n'
say "diy-sdwan hub '$NAME' is installed and enrolled"
printf '    web    : http://127.0.0.1:8080 (user admin, password in /etc/sdwand/web-password)\n'
printf '    data   : /etc/sdwand and /var/lib/sdwand\n'
printf '    note   : hub firewall enforcement is off\n'
