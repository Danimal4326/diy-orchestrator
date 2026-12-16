# diy-orchestrator API v1

The orchestrator is a push receiver. It issues a report key per project, the
project posts a monitoring report, and the orchestrator renders the last report.
It also serves a control channel: a control key polls commands and posts results.

Base URL: `https://orchestrator.example` (or the `DIY_ORCH_PUBLIC_URL` value). Every
API path below is relative to it.

## Authentication

Two independent mechanisms:

| Caller | Mechanism | Credential |
| --- | --- | --- |
| A project posting a report | Bearer token | A report key |
| A human or admin tool | Local administrator session or OIDC | Session cookie or Authentik login |
| A JSON admin client | OIDC session plus CSRF token | Session cookie and `X-CSRF-Token` |

The report key is bound to one project. It is not a user credential and it
cannot call the admin API.

Send the key on every report:

    Authorization: Bearer diyo_<key-id>_<secret>

The scheme is case-insensitive. The token must not be placed in a query string,
a URL, a log line or a referrer.

Configuration comes from the `.env` file named by `DIY_ORCH_CONFIG`. A loaded
file is authoritative. The public URL, OIDC settings, pepper and session key
can all be set there; inherited `DIY_*` values not named in the file are
ignored.

## Report key format

    diyo_<16 hex chars>_<64 hex chars>

- `diyo` identifies an orchestrator key.
- The first 16 hex characters are the key ID. It is public and used for lookup.
- The last 64 hex characters are 256 bits of `crypto/rand` output.

Only an HMAC-SHA256 digest of the secret is stored, keyed by a server pepper.
The plaintext key is returned once, when it is created. It cannot be recovered
from the orchestrator. Compare is constant time.

Keys carry one scope, `report:write` for reports or `control:execute` for the
command channel, and have an expiry. The default lifetime is 90 days
(`DIY_ORCH_KEY_TTL`); a creation request can shorten or lengthen it with `ttl_seconds`.
A project may have at most five active keys.

## Enrolling a deployment

### In the UI

A deployment is one enrolled daemon. The store and the admin API still call that
record a project; the UI calls it a deployment.

1. Open `/deployments` and choose **New deployment**.
2. Choose the project: diy-port, diy-key, diy-switch, diy-sdwan, diy-phone,
   diy-inference or Other. Each card carries Quick, Manual and Import; Details
   opens the project page with its requirements and setup guide.
3. Choose a method:
   - **Quick install**: available where a one-command bootstrap exists
     (diy-port today). Enter a deployment name, the Protect console address and
     an instance name. The next page shows one command to run on the target
     host. It redeems a single-use token, installs diy-port, writes the keys at
     mode `0600` and restarts the instance.
   - **Manual install**: any project. The next page shows the report endpoint,
     report key, control key and the project's setup guide. Install the agent
     yourself.
   - **Import existing**: a daemon that is already running. The next page shows
     the endpoint and both keys; add them to its environment and restart it.
4. Confirm the first report appears on the deployment page.

The key page is a one-time reference. The link opens a confirmation page; the
keys appear only after the POST reveal. Opening or posting the link again shows
an expired message instead of the keys.

**Manual install creates the deployment and issues the keys. It does not run
anything on the orchestrator host.** Quick is the exception: the command you
copy runs on the target host, not here.

The admin API still returns one report key. The UI additionally issues a control
key so the agent can poll commands. To do the same over the API, call the
add-key endpoint with `{"scopes":["control:execute"]}`.

### Quick enrollment token

Quick mode does not put the keys in the command. It mints a token:

    diyoe_<43 base64url characters>

The token is 256 bits, single-use, valid for 30 minutes, and kept only as a
SHA-256 digest in the orchestrator's memory. An orchestrator restart before the
command runs invalidates it; create another deployment. The generated command
writes the token to a 0600 temporary file and passes `--token-file`, so it is not
in the installer's argv. It can still appear in shell history while the command
is entered; that is why it is one-time and short-lived.

The target exchanges it for the keys:

    POST /api/v1/enroll
    Content-Type: application/json

    {"token":"diyoe_..."}

Success is `200`:

    {
      "schema": "diy.enroll/v1",
      "project": {"id":"9f2c1a44b7d8e310","name":"demo-port-2","kind":"diy-port"},
      "orchestrator": "https://orchestrator.example",
      "report_endpoint": "https://orchestrator.example/api/v1/report",
      "commands_endpoint": "https://orchestrator.example/api/v1/commands",
      "report_key": "diyo_<id>_<secret>",
      "control_key": "diyo_<id>_<secret>",
      "interval_seconds": 30
    }

The token is consumed by the first successful call. Unknown, expired and
already-used tokens all return a generic `401`. Attempts are rate limited per
remote address (`429` with `Retry-After`). The keys are returned once; the
orchestrator never shows them again.

The command fetched from `GET /install/diy-port.sh` does the exchange, clones
`https://github.com/hutchx86/diy-port`, runs its `scripts/install.sh`, writes:

    /etc/diy-port/orchestrator-<name>.env   0600

with `DIYPORT_ORCHESTRATOR_ENDPOINT`, `DIYPORT_ORCHESTRATOR_COMMANDS_ENDPOINT`,
`DIYPORT_ORCHESTRATOR_KEY`, `DIYPORT_ORCHESTRATOR_CONTROL_KEY`,
`DIYPORT_ORCHESTRATOR_INTERVAL` and optionally `DIYPORT_ORCHESTRATOR_CA`, then
adds a systemd drop-in that loads the file and restarts the instance. It never
prints a key. The script is public and contains no secret.

The token exchange is only safe over TLS. Over plaintext the server answers
only loopback, private, link-local and CGNAT clients unless the operator passes
`DIY_ORCH_ALLOW_PLAINTEXT`; do not do that for a real enrollment.

### Over the admin API

1. Fetch a CSRF token and its cookie:

       curl -c cookies.txt https://orchestrator.example/csrf

2. Create the project:

       curl -b cookies.txt \
         -H "X-CSRF-Token: <token>" \
         -H "Content-Type: application/json" \
         -d '{"name":"demo-key","kind":"diy-key","ttl_seconds":2592000}' \
         https://orchestrator.example/api/v1/admin/projects

Response `201`:

    {
      "project": {
        "id": "9f2c1a44b7d8e310",
        "name": "demo-key",
        "kind": "diy-key",
        "created_at": "2026-12-02T16:14:03Z",
        "keys": [
          {
            "id": "<key-id>",
            "name": "default",
            "scopes": ["report:write"],
            "created_at": "2026-12-02T16:14:03Z",
            "expires_at": "2027-03-02T16:14:03Z"
          }
        ],
        "last_report_at": null
      },
      "endpoint": "https://orchestrator.example/api/v1/report",
      "api_key": "diyo_<key-id>_<secret>",
      "warning": "Store this key now. It is not shown again."
    }

The `api_key` is absent from every later response.

If `kind` is set, every report for the project must use the same kind. If it is
empty, the first report fixes the kind in the UI but the key is not kind-bound.

## Reporting

    POST /api/v1/report
    Authorization: Bearer diyo_<id>_<secret>
    Content-Type: application/json

Rules:

- `Content-Type` must be `application/json` (a charset parameter is accepted).
- The body must contain exactly one JSON object and be at most 256 KiB.
- The payload must validate against `diy.info/v1`.
- `collected_at` is optional. If omitted, the orchestrator uses its own clock.
  A timestamp more than five minutes in the future is rejected.
- If the project has a kind, `kind` must match it.

Response `202 Accepted`:

    {
      "accepted": true,
      "project_id": "9f2c1a44b7d8e310",
      "received_at": "2026-12-02T16:15:10Z",
      "camera_names": {"<mac without separators>": "Driveway"}
    }

`camera_names` is optional. It is present when the deployment has a Protect API
key and the orchestrator has read the console: a MAC -> name map the daemon can
store for its own UI. It never contains a secret.

A report replaces the previous report for the project. There is no history
endpoint in v1; the orchestrator keeps the newest 120 numeric samples per
project in memory and restores them from `orchestrator.db` on restart.

A report may also carry `samples`, a bounded buffer the agent collected while it
could not deliver a report. The orchestrator inserts each one at its own
`collected_at` before the current reading, so reconnecting fills the gap with
real points. The outage marker stays on the chart: the data gap is a transport
event, not missing readings.

Each sample is `{"collected_at": "...", "metrics": {"cpu.percent": 31.2}}`.
Limits: at most 480 samples, at most 64 numeric keys per sample, each sample no
older than 7 days and not more than 5 minutes after the report's `collected_at`.
Keep the buffer compact; the whole report body is limited to 256 KiB.

Status codes:

| Code | Meaning |
| --- | --- |
| 202 | Accepted and stored |
| 400 | Malformed JSON, invalid payload, or future `collected_at` |
| 401 | Missing, unknown, expired or revoked key |
| 409 | Report kind does not match the project kind |
| 413 | Body over 256 KiB |
| 415 | Wrong `Content-Type` |
| 422 | Integration kind is not installed |
| 429 | Per-key rate limit exceeded |
| 500 | Server-side storage failure |
| 503 | Integration is installed but not loaded |

The 401 response is deliberately generic. It does not say whether the key ID
exists, is revoked, or is expired.

### Integration loading boundary

Every project has a kind. The kind must be installed and loaded on the
orchestrator before reports, commands, enrollment or project management are
accepted.

- `422 unknown_integration`: the kind is not installed. The project is not
  managed here. Do not retry until the integration is installed.
- `503 integration_not_loaded`: the kind is installed but not loaded. The
  response has `Retry-After: 60`; retry with backoff and keep the keys.
- `409 kind_mismatch`: the report kind differs from the stored project kind.

The error carries the kind and whether a retry can help:

    {
      "error": {
        "code": "integration_not_loaded",
        "message": "the diy-port integration is installed but not loaded on this orchestrator",
        "kind": "diy-port",
        "retryable": true
      }
    }

The same check applies to `GET /api/v1/commands`,
`POST /api/v1/commands/{id}/result`, `POST /api/v1/enroll`, project creation and
project-scoped admin mutations. Deleting a project stays available for cleanup.
Agents should treat `unknown_integration` as permanent until reconfigured and
`integration_not_loaded` as retryable with backoff.

## The diy.info/v1 payload

    {
      "schema": "diy.info/v1",
      "collected_at": "2026-12-02T16:15:10Z",
      "kind": "diy-key",
      "host_uuid": "6f0d6d9a2d7c4f1e8b3a5c9e0f2a7b6c",
      "instance": {
        "id": "hallway-key",
        "name": "hallway-key",
        "model": "UP-AI-KEY",
        "version": "1.4.2",
        "address": "192.0.2.41",
        "uptime_seconds": 1036800,
        "health": "ok",
        "adopted": true
      },
      "metrics": [
        {"key":"cpu.percent","label":"CPU","unit":"percent","value":12.4},
        {"key":"npu.percent","label":"NPU","unit":"percent","value":31.0},
        {"key":"temp.celsius","label":"Temp","unit":"celsius","value":47.5}
      ],
      "states": [
        {"key":"adopted","label":"Adopted","value":true,"severity":"ok"},
        {"key":"console","label":"Console","value":"console.example","severity":"ok"}
      ],
      "entities": [
        {
          "id":"queue.second_verifier",
          "kind":"queue",
          "name":"Second verifier",
          "health":"ok",
          "metrics":[
            {"key":"queued","label":"Queued","unit":"count","value":0},
            {"key":"running","label":"Running","unit":"count","value":1}
          ],
          "states":[]
        }
      ],
      "links": {"ui": "/", "health": "/healthz"}
    }

| Field | Type | Required | Notes |
| --- | --- | --- | --- |
| `schema` | string | yes | Must be `diy.info/v1` |
| `collected_at` | RFC 3339 | no | Defaults to receive time |
| `kind` | string | yes | `diy-key`, `diy-port`, `diy-sdwan` or another label |
| `host_uuid` | string | no | Stable identifier reported by `diy-host`. Deployments share host metrics through their admin-assigned host, not through an arbitrary report UUID |
| `instance.id` | string | yes | Stable id inside the project |
| `instance.name` | string | no | Display name; falls back to the project name |
| `instance.model` | string | no | Shown in the project view |
| `instance.version` | string | no | Firmware or software version |
| `instance.address` | string | no | Management address |
| `instance.uptime_seconds` | integer | no | Seconds since start |
| `instance.health` | string | yes | `ok`, `degraded`, `error`, `unknown` |
| `instance.adopted` | boolean | no | Whether a console adopted the device |
| `metrics[]` | array | no | Named readings |
| `states[]` | array | no | Named facts with a severity |
| `entities[]` | array | no | Sub-devices or work units |
| `links` | object | no | Relative links for the UI |
| `samples[]` | array | no | Buffered history for backfill; see above |
| `samples[].collected_at` | RFC 3339 | yes | When the agent took the reading |
| `samples[].metrics` | object | yes | Up to 64 `key: number` pairs |

A metric:

| Field | Type | Required | Notes |
| --- | --- | --- | --- |
| `key` | string | yes | Stable identifier, for example `cpu.percent` |
| `label` | string | no | Display label; falls back to `key` |
| `unit` | string | yes | See the units table |
| `value` | number, string or boolean | yes | Numeric values feed sparklines |

Units: `percent`, `bytes`, `bytes_per_second`, `seconds`, `celsius`, `count`,
`hertz`, `ratio`, `text`. `ratio` is `0.0` to `1.0`. An unknown unit is
rendered as text.

A state:

| Field | Type | Required | Notes |
| --- | --- | --- | --- |
| `key` | string | yes | Stable identifier |
| `label` | string | no | Display label |
| `value` | number, string or boolean | yes | Rendered as text |
| `severity` | string | yes | `ok`, `warn`, `error`, `info` |

An entity:

| Field | Type | Required | Notes |
| --- | --- | --- | --- |
| `id` | string | yes | Stable identifier |
| `kind` | string | yes | `site`, `peer`, `camera`, `stream`, `queue`, `model`, ... |
| `name` | string | no | Display name |
| `health` | string | yes | `ok`, `degraded`, `error`, `unknown` |
| `metrics[]` | array | no | Same metric shape |
| `states[]` | array | no | Same state shape |

Adding fields is compatible within v1. Removing or renaming a field, changing a
unit's meaning, or changing an endpoint needs a new schema value. Clients and
the orchestrator ignore unknown fields.

## Admin API

All admin endpoints require a local administrator session or OIDC. All
state-changing requests also require a CSRF token.

### Get a CSRF token

    GET /csrf

Returns `{"token":"..."}` and sets `diyo_csrf`, an `HttpOnly`, `SameSite=Strict`
cookie. Send the token back in `X-CSRF-Token` for JSON requests, or as the
`csrf` form field for HTML forms. Tokens live for 12 hours.

### List projects

    GET /api/v1/admin/projects

Returns `{"schema":"diy.orchestrator.projects/v1","projects":[...]}`. Keys are
returned as metadata only; the secret is never present.

### Create a project

    POST /api/v1/admin/projects
    Content-Type: application/json

    {"name":"demo-key","kind":"diy-key","ttl_seconds":2592000}

`name` is 1 to 64 characters, unique case-insensitively, and must not contain
control characters. `kind` is optional and limited to `a-z`, `0-9`, `.` and `-`.
`ttl_seconds` is optional; `0` uses the daemon default.

Returns `201` with the project, the report endpoint and the one-time `api_key`.

### Delete a project

    DELETE /api/v1/admin/projects/{id}
    Content-Type: application/json

    {"confirm":true}

Removes the project, revokes its keys and deletes its stored report. This is the
way to clear an enrollment that was never completed, so no report or capability
is required. Returns `204` on success and `404` for an unknown project.

Returns `409 host_installed` for a deployment that a host agent installed and has
not uninstalled, and `409 host_in_use` for a host that still has deployments.

### Add a key

    POST /api/v1/admin/projects/{id}/keys
    Content-Type: application/json

    {"name":"backup","ttl_seconds":2592000}

Returns `201` with the project and the one-time `api_key`. At most five active
keys per project.

### Revoke a key

    POST /api/v1/admin/projects/{id}/keys/{keyID}/revoke

Returns `200` with `{"revoked":true}`. Revocation is immediate and idempotent.
The key stays visible in the project view with status `revoked`.

### Rotate a key

    POST /api/v1/admin/projects/{id}/keys/{keyID}/rotate
    Content-Type: application/json

    {"ttl_seconds":2592000}

Revokes the old key and issues a replacement with the same name and scopes in
one write. Returns `201` with the one-time `api_key`. Use this for scheduled
rotation; do not delete the old key and create an unrelated one.

### Fleet snapshot

    GET /api/v1/fleet

Returns `{"schema":"diy.orchestrator.fleet/v1","generated_at":"...","projects":[...]}`,
including each project's last report.

### Health

    GET /healthz

Unauthenticated liveness probe. Returns `{"status":"ok"}`.

## Errors

Every JSON error has this shape:

    {"error":{"code":"kind_mismatch","message":"report kind does not match the project kind"}}

| `code` | HTTP | Meaning |
| --- | --- | --- |
| `unauthorized` | 401 | Missing or invalid report key |
| `csrf_failed` | 403 | Missing or invalid CSRF token |
| `not_found` | 404 | Project or key does not exist |
| `invalid` | 400 | Invalid project name or kind |
| `invalid_json` | 400 | Body is not one JSON object |
| `invalid_report` | 400 | Payload failed `diy.info/v1` validation |
| `kind_mismatch` | 409 | Report kind differs from the project kind |
| `no_kind` | 409 | The project has not reported a kind yet |
| `too_many_keys` | 409 | Five active keys already exist |
| `payload_too_large` | 413 | Report over 256 KiB |
| `unsupported_media_type` | 415 | Content-Type is not JSON |
| `unknown_integration` | 422 | The integration kind is not installed |
| `rate_limited` | 429 | Per-key report rate exceeded |
| `integration_not_loaded` | 503 | The integration is installed but not loaded |
| `auth_not_configured` | 503 | No authentication manager is configured |
| `internal` | 500 | Server-side failure |

## Rate limits

The report endpoint allows 60 requests per minute per key by default
(`DIY_ORCH_REPORT_RATE`), with a burst of `max(5, perMinute/6)`. The bucket refills
continuously. A `429` includes `Retry-After: 1`.

The rate limit is per key, not per IP. A client that rotates keys to evade the
limit is a provisioning problem and should be handled by revoking the keys.

## Key lifecycle

1. **Issue.** Create a project or add a key. Copy the key once, into the
   project's secret store. Never into a repository, a world-readable file, or a
   command line that lands in shell history.
2. **Use.** The project posts reports or polls commands. `last_used_at` and the
   audit log record use; the key itself never appears.
3. **Renew.** While a key is in use, the orchestrator extends its expiry
   automatically. On any authenticated request, if the key is within
   `-key-renew-window` (default 30 days) of expiry, its expiry moves to now +
   `DIY_ORCH_KEY_TTL` (default 90 days). The key value does not change and the agent
   does nothing. A key that is unused for the full TTL expires.
4. **Rotate.** Optional. `rotate` revokes the old key and returns a replacement.
   Use it when you want a new secret, or on suspicion. Deploy the new key,
   confirm reports, then let the old one stay revoked.
5. **Revoke.** On decommission or compromise, revoke the key. It stops working
   on the next request. Reports already stored remain until the project is
   removed from the store.

Key expiry is enforced at authentication. An expired key returns `401`; the
deployment page shows the expiry date, `auto-renews` or `renews on next use`, and
`expired` status.

Renewal is sliding expiry, not secret rotation. A leaked key that stays active
does not age out; revoke it. Use `rotate` when you want a new secret.

## Automatic provisioning

When the orchestrator provisions a project itself, it must inject the same two
values a human would copy:

- the report endpoint: `https://orchestrator.example/api/v1/report`
- a project-scoped report key

The injection must use a secret channel: cloud-init `write_files` with mode
`0600`, a systemd `LoadCredential`, an Ansible `no_log` task, or the platform's
secret store. The key must not be baked into an image, a public repo, a
world-readable environment file, or a command-line argument.

A provisioning job can call `POST /api/v1/admin/projects`, keep the returned
`api_key` only long enough to install it, and record the project ID. The key is
scoped to `report:write`, bound to one project, and expires. The same
OIDC/CSRF rules apply as to a human admin.

The enrollment-token flow removes the long-lived key from the provisioning
step: quick mode mints a `diyoe_` token, the target exchanges it at
`POST /api/v1/enroll`, and only the target ever sees the keys. A provisioning
job can use the same exchange instead of copying the admin API's `api_key`.

## Control plane

Control uses a separate `control:execute` key. It runs over the same outbound
connection as reporting: the agent polls for typed commands, executes one, and
posts the result. Commands are not arbitrary shell; they come from a fixed
catalog per kind with typed parameters and a destructive-confirmation flag.

Agent endpoints:

| Method | Path | Auth | Purpose |
| --- | --- | --- | --- |
| GET | `/api/v1/commands` | control key | Fetch the next pending command, or `204`; optional `?wait=25s` long-poll |
| POST | `/api/v1/commands/{id}/result` | control key | Post `succeeded` or `failed` |

Admin endpoints, behind a local administrator session or OIDC, plus CSRF:

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/api/v1/admin/projects/{id}/commands` | List command history |
| POST | `/api/v1/admin/projects/{id}/commands` | Queue a command |
| POST | `/api/v1/admin/projects/{id}/commands/{cmdID}/cancel` | Cancel a pending command |

Both agent endpoints and the project-scoped admin endpoints refuse an unknown
or unloaded integration with `unknown_integration` or `integration_not_loaded`.
`GET /api/v1/commands` returns 503 with `Retry-After` while the kind is
unloaded; the agent should back off and keep its key. Deleting the project
remains available for cleanup.

`wait` accepts a duration or seconds and is capped at 25 seconds. At most four
requests may wait for one project; another gets `429` with `Retry-After: 1`.
Before claiming a command after a wait, the server re-checks the control key,
expiry, project kind and integration state. An idle timeout returns `204`.

Capabilities are advertised in the report (`capabilities`), and the
orchestrator only accepts advertised actions. Commands are held in memory only;
secret parameters and results are never persisted or written to the audit log.
For `site.delete`, the API validates `confirm_name` against the selected site in
the last report before queueing; the UI shows the sites as a dropdown and keeps
the delete button disabled until the name matches. When an action is opened
from a site page, the UI preselects the site and sends `site_id` as a hidden
field; the API still requires it in `params`.

The diy-port page reads `camera` entities. `fps` and `inference_ms` are
metrics; `stream` (resolution, e.g. `3840x2160`) and `ip` (camera address) are
states. A camera counts as disconnected when its health is `error` or it
reports an `offline` state; the section head shows the connected count out of
the reported total.

The diy-sdwan site page reads `lan_subnets`, `disabled_peers` and `cert_status`
states from the site entities reported by the hub. The route table is inline on
the site page. A `cert_status` of `changed` shows the red re-pin banner. Agents
that do not report these states show "not reported" and assume routes are
enabled and the certificate is unchanged.
See [control-plane.md](control-plane.md) for the catalog, lifecycle, lease and
at-least-once rules.

## Security model

What the implementation does:

- **256-bit keys** from `crypto/rand`; the secret is never stored, only an
  HMAC-SHA256 digest keyed by a server pepper (`apikey.LoadOrCreatePepper`).
- **Constant-time comparison** of the digest.
- **One-time display** for issued keys. The plaintext key is not in the store,
  the API responses, or the audit log.
- **Scoped, expiring keys**: `report:write`, 90-day default, five active keys
  maximum, immediate revocation and rotation.
- **Generic 401**: no key-ID existence oracle.
- **Per-key rate limiting** and a 256 KiB body cap.
- **Strict payload validation** before storage.
- **Project-kind binding**: a key for one kind cannot post another kind.
- **TLS enforcement**: with `DIY_ORCH_PROTOCOL=http`, plaintext requests are
  refused unless the TCP peer is loopback, private, link-local or CGNAT.
  `DIY_ORCH_ALLOW_PLAINTEXT=1` lifts that. `protocol=https` serves TLS directly
  and `protocol=proxy` trusts a TLS terminator. A non-loopback listen also needs
  `DIY_ORCH_PUBLIC_URL`.
- **OIDC for humans**, with a signed session cookie (`HttpOnly`,
  `SameSite=Lax`, `Secure` under TLS) and an ID-token verifier from
  `go-oidc`. Authentik must have an explicit signing key selected.
- **CSRF**: a double-submit token for every state-changing admin request.
- **Security headers**: CSP without inline script, `nosniff`, `DENY` framing,
  `no-referrer`, HSTS under TLS.
- **Local administrator always on**: there is no no-auth mode. First
  setup needs the one-time code from the log. Five failed sign-ins per address
  lock it out for 15 minutes, and at most two password hashes run at once.
- **Revocable sessions**: each session carries an ID and a generation. Logout
  revokes the ID; a password change, credential reset or local-login toggle
  bumps the generation and ends every session, OIDC sessions included.
- **OIDC email verification**: with an allowlist, the ID token must carry
  `email_verified: true` unless `DIY_ORCHESTRATOR_OIDC_ALLOW_UNVERIFIED_EMAIL` is set.
- **Plaintext opt-in**: an `http://` `DIY_ORCH_PUBLIC_URL` on a public address or a
  hostname needs `DIY_ORCH_ALLOW_PLAINTEXT=1`; installers and the host agent refuse such
  plaintext code downloads unless given `--allow-plaintext` /
  `DIY_HOST_ALLOW_PLAINTEXT=1`. Loopback, private and CGNAT addresses need no
  opt-in.
- **Command secrets**: secret parameters are replaced with `[redacted]` once a
  command finishes, and each project keeps at most 100 finished commands.
- **Protect pinning**: the API key is only sent to the console saved with it.
  Settings saved before pinning must be saved again.
- **Audit log**: append-only JSON lines for project and key lifecycle events,
  rejected authentication and rate limits. Accepted high-volume reports are not
  logged. No tokens or hashes.
- **File permissions**: state directory `0700`, `projects.json`, report files,
  `orchestrator.db` (and its WAL sidecars), `protect/<project-id>.json`, pepper
  and session key `0600`. Atomic writes with `fsync`.
- **Sample history**: the last 120 report samples per project are kept in
  memory and restored from SQLite on startup, so the CPU/RAM/DISK curves
  survive a restart. Raw rows are pruned after the runtime retention setting
  (7 days by default); the Settings page writes that value to `settings.json`.
  A `diy-host` project stores its host metrics once; deployments assigned to
  that host through Settings merge the same series. The agent's `host_uuid`
  identifies the host project but does not let a report select another host's
  series. Totals such as `mem.total_bytes`, `storage.total_bytes`,
  `cameras.total`, `sites.total`, `peers.total` and `ports.total` are written
  only when the value changes.

Out of scope for v1:

- Multi-tenant isolation between projects. A key can only affect its own
  project, but every project is visible to every admin.
- Querying or exporting the stored sample history through the API. The UI reads
  a bounded tail per project; the database keeps raw rows for the retention
  window.
- Hardware-backed key storage. The pepper and session key are files.

## Examples

Create a project and capture the key:

    export ORCH=https://orchestrator.example
    TOKEN=$(curl -s -c cookies.txt "$ORCH/csrf" | jq -r .token)
    curl -s -b cookies.txt -H "X-CSRF-Token: $TOKEN" \
      -H "Content-Type: application/json" \
      -d '{"name":"demo-key","kind":"diy-key"}' \
      "$ORCH/api/v1/admin/projects" > project.json
    KEY=$(jq -r .api_key project.json)

Post a report:

    curl -s -o /dev/null -w '%{http_code}\n' \
      -H "Authorization: Bearer $KEY" \
      -H "Content-Type: application/json" \
      --data @report.json \
      "$ORCH/api/v1/report"

Revoke:

    PID=$(jq -r .project.id project.json)
    KID=$(jq -r .project.keys[0].id project.json)
    curl -s -b cookies.txt -H "X-CSRF-Token: $TOKEN" -X POST \
      "$ORCH/api/v1/admin/projects/$PID/keys/$KID/revoke"
