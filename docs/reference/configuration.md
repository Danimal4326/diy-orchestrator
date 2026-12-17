# Configuration

The binary has no flags. It reads the file named by `DIY_ORCH_CONFIG`; if unset
it looks for `./.env`, then `/etc/diy-orchestrator/env`. A loaded file is
authoritative: inherited `DIY_*` settings not named in the file are ignored, so
a stale shell variable cannot change a configured instance.

## Environment

| Entry | Default | Meaning |
| --- | --- | --- |
| `DIY_ORCH_LISTEN` | `127.0.0.1:8095` | HTTP listen address |
| `DIY_ORCH_PUBLIC_URL` | required | External base URL used in issued endpoints |
| `DIY_ORCH_PROTOCOL` | `http` | `http`, `https` (built-in TLS) or `proxy` (TLS at a reverse proxy) |
| `DIY_ORCH_STATE_DIR` | `$XDG_STATE_HOME/diy-orchestrator` | Registry, reports, samples, pepper, session key, audit |
| `DIY_ORCH_TLS_CERT`, `DIY_ORCH_TLS_KEY` | empty | Required for `protocol=https`; leave empty for `http` and `proxy` |
| `DIY_ORCH_TRUSTED_PROXIES` | empty | CIDRs allowed to supply `X-Forwarded-For` / `X-Real-IP`; required for `proxy` |
| `DIY_ORCH_ALLOW_PLAINTEXT` | false | Serve plaintext outside the default private ranges and accept an `http://` public URL on a public host. Valid only with `protocol=http` |
| `DIY_ORCH_STALE_AFTER` | `5m` | Age after which a report is stale |
| `DIY_ORCH_REPORT_RATE` | `60` | Reports per minute per key |
| `DIY_ORCH_KEY_TTL` | `2160h` | Default API key lifetime |
| `DIY_ORCH_KEY_RENEW_WINDOW` | `720h` | Extend a key when it is within this window of expiry; must be shorter than the TTL |
| `DIY_ORCH_SAMPLE_RETENTION` | `168h` | Initial sample-retention window. A value saved from Settings in `settings.json` overrides it at startup |
| `DIY_ORCH_AUDIT_MAX_BYTES` | `16777216` | Rotate `audit.jsonl` at this size; five old files are kept |
| `DIY_ORCH_HOST_BIN_DIR` | empty | Directory of `diy-host` release assets |
| `DIY_ORCH_INTEGRATION_DIR` | empty | Directory of integration manifests |
| `DIY_ORCH_DISABLE_INTEGRATIONS` | empty | Seed the disabled set on first run only; later runs use `<state>/integrations.json` |
| `DIY_ORCH_MOCK` | false | Seed synthetic projects in a temporary state directory |
| `DIY_ORCH_RESET_LOCAL_PASSWORD` | false | Clear the local admin password and show first-run setup |
| `DIY_ORCHESTRATOR_OIDC_ISSUER` | empty | Authentik issuer URL |
| `DIY_ORCHESTRATOR_OIDC_CLIENT_ID` | empty | Authentik client ID |
| `DIY_ORCHESTRATOR_OIDC_CLIENT_SECRET` | empty | Authentik client secret |
| `DIY_ORCHESTRATOR_OIDC_REDIRECT_URL` | empty | OIDC callback URL |
| `DIY_ORCHESTRATOR_OIDC_ALLOWED_EMAILS` | empty | OIDC email allowlist |
| `DIY_ORCHESTRATOR_OIDC_ALLOWED_DOMAINS` | empty | OIDC email domain allowlist |
| `DIY_ORCHESTRATOR_OIDC_ALLOW_UNVERIFIED_EMAIL` | false | Accept emails not marked `email_verified` |
| `DIY_ORCHESTRATOR_ALERT_WEBHOOK` | empty | URL for alert lifecycle webhooks |
| `DIY_ORCHESTRATOR_PEPPER` | generated | HMAC pepper, 32+ bytes hex or base64. Losing it invalidates every key |
| `DIY_ORCHESTRATOR_SESSION_KEY` | generated | Session cookie signing key, 32+ bytes hex or base64 |

`DIY_ORCHESTRATOR_PUBLIC_URL`, `DIY_ORCHESTRATOR_TRUSTED_PROXIES` and
`DIY_HOST_BIN_DIR` are accepted aliases. Unknown `DIY_*` keys are rejected, and
a duplicate key is an error.

## State files

All files are 0600 inside a 0700 directory:

- `projects.json`: project registry and key digests.
- `reports/<project-id>.json`: latest report.
- `orchestrator.db`: SQLite sample history (WAL, with `-wal` and `-shm`). Raw
  samples are pruned after the retention window.
- `settings.json`: runtime sample retention saved by the Settings page.
- `protect/<project-id>.json`: optional Protect console API key and TLS choice.
- `auth.json`: local users, groups, OIDC links and sessions.
- `alerts.json`: alert history and webhook lifecycle.
- `integrations.json`: enabled and disabled integration kinds.
- `pepper`: HMAC pepper.
- `session.key`: session signing key.
- `audit.jsonl`: append-only security events. It rotates to `.1` to `.5` at
  `DIY_ORCH_AUDIT_MAX_BYTES`; five old files are kept.
