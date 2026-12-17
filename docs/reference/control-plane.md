# Control plane v1

The control plane runs over the same outbound connection as monitoring. The
agent polls the orchestrator for typed commands, executes them, and posts the
result. There is no inbound connection to the device.

A command is not arbitrary shell. It is a named action from a fixed catalog,
with typed parameters, an optional destructive confirmation, and a result
object.

## Credentials

Control uses a separate key from reporting:

- report key: scope `report:write`
- control key: scope `control:execute`

The agent uses the report key for `POST /api/v1/report` and the control key for
`GET /api/v1/commands` and `POST /api/v1/commands/{id}/result`. The keys are
independent, so a leaked report key cannot control a device and a leaked control
key cannot forge reports. Both are 256-bit, HMAC-hashed at rest, one-time
display, expiring, revocable and rotatable.

The agent reads the control key from its project prefix, for example
`DIYPORT_ORCHESTRATOR_CONTROL_KEY`. The old `DIY_ORCHESTRATOR_CONTROL_KEY` still
works with a one-time warning.

## Capabilities

An agent advertises the actions it executes in the report:

    "capabilities": ["site.sync", "routes.set_enabled", "host.reboot"]

The orchestrator only offers and accepts actions the agent advertises. If the
capability list is empty, the deployment page shows no actions and the admin API
returns `409 unsupported_action`.

Capabilities are per report, so an upgrade that adds an action takes effect on
the next report.

## Agent endpoints

### Fetch a command

    GET /api/v1/commands
    GET /api/v1/commands?wait=25s
    Authorization: Bearer <control key>

Returns `200` with one command, or `204 No Content` when nothing is pending or
another command is still in flight.

An optional `wait` duration or number of seconds parks the request until a
command is queued or the timeout expires. The server caps the wait at 25 seconds
to stay below its HTTP write timeout. At most four requests may wait for one
project at once; an extra request gets `429 Too Many Requests` with
`Retry-After: 1`. A parked request re-checks the control key, key expiry, project
kind and integration state before claiming a command, so a key revoked or an
integration disabled during the wait cannot receive one. Command completion
wakes waiters for the next command.

    {
      "command": {
        "id": "cmd_9f2c1a44b7d8",
        "project_id": "9f2c1a44b7d8e310",
        "action": "routes.set_enabled",
        "params": {"site_id": "site-a", "peer_id": "peer-b", "enabled": false},
        "status": "delivered",
        "created_at": "2026-12-02T16:40:00Z",
        "delivered_at": "2026-12-02T16:40:05Z",
        "lease_until": "2026-12-02T16:41:05Z",
        "attempts": 1,
        "requested_by": "admin@example.net"
      }
    }

The fetch marks the command delivered and starts a 60-second lease. Only one
command per project is in flight at a time.

Agents should use `?wait=25s` with a client timeout longer than the wait. A
clean `204` is normal and the next long poll can start immediately; transport
errors use jittered backoff and must not treat a revoked key's `401` or a waiter
cap `429` as a successful idle wait. The agent must remember the last completed
command IDs and ignore a redelivery it has already executed. Delivery is
at-least-once: if the agent fetches a command and crashes before posting the
result, the lease expires and the command is redelivered, up to three attempts.

### Post a result

    POST /api/v1/commands/{id}/result
    Authorization: Bearer <control key>
    Content-Type: application/json

    {"status": "succeeded", "result": {"site_id": "site-a", "enabled": false}}

or:

    {"status": "failed", "error": "precondition_failed: a camera is paired"}

`status` is `succeeded` or `failed`. A repeat result for the same command is
idempotent: the orchestrator returns the stored terminal state.

Some results carry generated secrets (`site.create` and `site.config` include
the WireGuard config with its private key). Those keys are redacted in the
command history and the admin API. The deployment page offers a one-time
reveal; the result is shown on a dedicated page once and the stored copy is
replaced with `[redacted]`. Re-run the action to generate a new key. The audit
log records `command_result_revealed` without the value.

Status codes:

| Code | Meaning |
| --- | --- |
| 200 | Result recorded or already terminal |
| 400 | Malformed body or invalid status |
| 401 | Missing, wrong, expired or revoked control key |
| 404 | Command not found for this project |
| 409 | Command is not in the delivered state |

## Admin endpoints

All admin endpoints use a local administrator session or OIDC, plus a CSRF
token for state-changing requests.

### Queue a command

    POST /api/v1/admin/projects/{id}/commands
    Content-Type: application/json

    {
      "action": "routes.set_enabled",
      "params": {"site_id": "site-a", "peer_id": "peer-b", "enabled": false},
      "confirm": false
    }

Returns `201` with the queued command. `confirm` must be `true` for an action
marked destructive. The action must be advertised by the agent. Parameters are
validated against the catalog: required fields, types, select options, and
unknown fields are rejected.

### List commands

    GET /api/v1/admin/projects/{id}/commands

Returns `{"schema":"diy.orchestrator.commands/v1","commands":[...]}` newest
first, with secret parameters redacted. History is in memory.

### Cancel a command

    POST /api/v1/admin/projects/{id}/commands/{cmdID}/cancel

Cancels a pending command. A delivered command is already in flight and returns
`409 in_flight`. A terminal command is returned unchanged.

## Lifecycle

    pending -> delivered -> succeeded
                        -> failed
    pending -> cancelled
    pending -> expired
    delivered -> pending (lease expired, attempts left)
    delivered -> expired (attempts exhausted)

- Pending commands expire after 10 minutes.
- The delivery lease is 60 seconds.
- A command is redelivered at most 3 times.
- Only one command per project is in flight, which avoids two conflicting site
  edits racing on the same device.
- Commands are held in memory only. A restart drops pending commands and
  history. This is deliberate: parameters may contain secrets and results may
  contain private keys, so neither is written to disk.

## Action catalog

### diy-host

| Action | Destructive | Parameters |
| --- | --- | --- |
| `host.update` | no, interruptive | none |
| `host.deploy` | no, interruptive | `project_id`, `project_name`, `kind`, `token` (secret), `console`, `instance_name`, `parent_iface`, `accel`, `force`, plus the server-built `install` descriptor |
| `host.undeploy` | no, interruptive | `project_id` |

`host.update` downloads the orchestrator's current `diy-host` binary, verifies
its SHA-256 checksum, replaces the running executable and re-execs it with the
same arguments.

`host.deploy` installs an integration on the host. The orchestrator creates the
deployment, assigns `HostID`, issues a one-time enrollment token and queues the
command. The command carries an `install` descriptor built from the integration
manifest: console mode, parent/accel flags, installer path, unit pattern, source
directory, interface, single-instance flag and result keys. The agent validates
the descriptor, downloads the integration installer from the orchestrator, runs
it with the token in `DIY_ORCHESTRATOR_TOKEN` rather than argv, and records a
deployment marker so a redelivered command does not reinstall. `diy-port`,
`diy-key` and `diy-sdwan` have host installers. The diy-key installer clones the
project, builds a venv, creates the instance with its own instance manager and
writes the orchestrator keys into the instance's `diykey.env`; PostgreSQL and
optional AI models are separate setup. The diy-sdwan installer builds the Go
binary, starts a full WireGuard hub with `-manage-hub-wg`, an empty inventory
and a loopback password UI, and leaves `-enforce-hub-forwarding` off.

The host page's Reinstall action rotates the deployment's active report and
control keys, issues a fresh token and queues `host.deploy` with `force:true`,
so the agent runs the installer even when a success marker already exists.

`host.undeploy` reads that marker. For diy-port it stops and disables the unit,
removes the unit, drop-in and per-instance env file, removes the instance from
the project registry so the name can be reused, reloads systemd and deletes the
marker. For diy-key it calls the project's instance manager with
`--keep-state`, removes the orchestrator env and deletes the marker. Both leave
the integration's checkout and state data in place.

For diy-sdwan it stops and disables the unit, takes the recorded WireGuard
interface down, removes the generated WireGuard config, the IPv4 forwarding
drop-in, the orchestrator env, reporter/control files and generated web
password, reloads systemd and deletes the marker. The inventory, password hash
and `/var/lib/sdwand` are retained as state. The orchestrator project is not
deleted automatically; delete it from its deployment page after the uninstall
succeeds.

### diy-sdwan

| Action | Destructive | Parameters |
| --- | --- | --- |
| `site.create` | no | `id`, `name`, `console_addr`, `api_key` (secret), `console_cert_url`, `unifi_site_id`, `role` (hub or spoke), `lan_subnets` (list), `endpoint`, `listen_port`, plus the exposure fields below |
| `site.update` | no | `site_id`, plus any of `name`, `console_addr`, `api_key` (secret), `console_cert_url`, `lan_subnets`, and the exposure fields |
| `site.delete` | yes | `site_id`, `confirm_name` |
| `site.sync` | no | `site_id` |
| `site.config` | no | `site_id` |
| `routes.set_enabled` | no | `site_id`, `peer_id`, `enabled` |
| `endpoint.set` | no | `site_id`, `endpoint` |
| `cert.pin` | no | `site_id` |
| `hub.apply` | yes | none |

Exposure fields: `exposure` (`open`, `restricted`, or `unchanged` on update),
`exposure_peers` (list of site IDs), `exposure_egress_limited` and
`exposure_ingress_limited` (false exposes all subnets), and
`exposure_egress_subnets` / `exposure_ingress_subnets` (lists of CIDRs).
`open` exposes every site; `restricted` uses the peer and subnet lists.
`exposure_json` takes a full `site.Exposure` object for per-peer or asymmetric
rules and overrides the simple fields.

`site.create` adds a UniFi console site to the inventory and generates its
WireGuard config. It does not deploy or configure hardware. The result includes
the generated config, which contains a private key and is shown once; run the
action again for a new key. `site.update` cannot change `role` or `kind`; those
are fixed at creation and are changed in the sdwand UI.

FRITZ!Box sites are not implemented in the orchestrator. `site.create` only
accepts UniFi consoles, and the old `fritzbox.add` action has been removed. The
sdwand web UI still manages FRITZ!Box sites locally; the orchestrator shows
those sites for monitoring with control disabled.

`cert.pin` fetches the console's current certificate and pins it. The operator
does not supply a fingerprint.

### diy-port

| Action | Destructive | Parameters |
| --- | --- | --- |
| `instance.create` | no | `name`, optional `iface`, `mac` |
| `instance.restart` | no | `name` |
| `instance.model` | no | `name`, `model` (`AI Port` or `AI Port X`) |
| `instance.destroy` | yes | `name`, `confirm_name` |
| `instance.list` | no | none |
| `settings.get` | no | none |
| `settings.set` | no | `values` (JSON object string), `restart` (bool) |
| `settings.restart` | no | none |

`instance.create` creates a local instance but does not enroll it in the
orchestrator; create a separate project and key for it, or let the provisioning
job do it. `restart`, `model` and `destroy` only target the instance that owns
the control key.

`settings.get` returns the same catalog the local console renders:

    {"settings": {
       "modules": <catalog.describe_modules(values)>,
       "system":  <catalog.SYSTEM rows with value/set/from_file/from_env>,
       "target":  <targets.detect(...)>,
       "pending": <saved keys that differ from the running process>
    }}

`settings.set` validates the supplied keys against the same catalog, writes
them with `envfile.write` (atomic, mode 0600, five backups) and returns a fresh
snapshot under `settings`, plus `changed` and `backup`. `restart` is optional;
when it is true the result is posted before the instance unit is restarted.
Secret values are never returned by `settings.get`; a blank secret in
`settings.set` keeps the stored value.

`settings.restart` restarts the instance unit and posts its result first.

`instance.model` selects the catalogue identity the device advertises: `AI Port`
(sysid `0xa5f1`, `UVC AI Port`) or `AI Port X` (sysid `0xa5f5`,
`UP AI PORT X`, firmware 5.4.1). It writes the per-instance identity overrides
and pins the advertised firmware, then restarts the instance. It never writes
the device name: Protect owns that and pushes renames through
`ChangeDeviceSettings`. It is refused while any camera is paired: the two
models have different capacity and Protect does not intend a live re-type. The
orchestrator disables the form when the last report contains a camera entity.

`instance.destroy` stops and removes the instance but leaves the state
directory in place.

### diy-key

| Action | Destructive | Parameters |
| --- | --- | --- |
| `host.reboot` | yes | none |
| `settings.get` | no | none |
| `settings.set` | no | `values` (JSON object string), `restart` (bool) |
| `settings.restart` | no | none |
| `settings.set_interval` | no | `seconds` (1..86400), saved orchestrator config only |

The host goes offline for the reboot. The project shows stale until the next
report.

`settings.get`, `settings.set` and `settings.restart` use the same contract as
diy-port: the catalog and current values come from the local console's
`catalog.py`, values are written to `diykey.env` through `envfile.write`, and a
restart is applied after the result is posted. VLM/STT consent fields remain
local-only and are excluded from the orchestrator settings form.

## Security model

- Separate `control:execute` scope; the report key cannot fetch or complete
  commands.
- Capability check before queueing and before the agent executes.
- Fixed catalog, typed parameters, unknown operator fields rejected. Server
  code queues `host.deploy` through `SubmitInternal` so it can add the install
  descriptor; the action and confirmation are still validated, and API callers
  cannot supply the descriptor. The agent validates the installer path,
  source directory and unit pattern before running the orchestrator-served
  script; callers cannot supply a command or script.
- Destructive actions require `confirm:true` in the API and a checkbox in the
  UI.
- Secret fields are redacted in admin list, get and create responses, and never
  appear in the audit log.
- Command parameters and results are held in memory only and are not persisted.
- One command per project in flight, so conflicting edits cannot race.
- Leases and bounded retries prevent a lost command from hanging forever.
- Audit events: `command_created`, `command_delivered`, `command_result`,
  `command_result_revealed`, `command_cancelled`, `command_unauthorized`. No
  parameters or results.
- The agent re-checks local preconditions before acting. The orchestrator check
  is an affordance, not the security boundary.

## Agent requirements

- Long-poll `GET /api/v1/commands?wait=25s` with the control key and a client
  timeout longer than the wait. Treat `204` as normal and reconnect immediately;
  use jittered backoff for transport failures and honor `Retry-After` on `429`.
- Deduplicate by command ID; the channel is at-least-once.
- Validate the action and parameters again locally.
- Re-check preconditions; the model switch needs a writable env file and a known model.
- Return `failed` with a short reason instead of hanging.
- Never log the control key, command parameters that are secret, or results
  that contain private keys.
- Advertise the implemented actions in the report `capabilities`.

## UI

The deployment page starts with a project detail card and a CPU, RAM and disk
strip. The strip shows the current percentage and a sparkline from the last
reports. The series come from `cpu.percent`, `mem.*`, and `storage.*` or
`disk.*` in the report; an agent that does not report them shows `n/a` and
`no history yet`.

Below the header, `diy-sdwan` shows the site list from the last report's `site`
entities. Open a site to see its route table and site actions. Sync now is in
the site header, below the health and route pills. The actions cover edit,
WireGuard config, endpoint, certificate and delete. Project settings such as
hub apply stay on the deployment page. The other kinds use the same single
inline action panel.

The site header mirrors the project header's height with a site stats strip
(peers, throughput, handshake), so moving from the project to a site does not
jump the menu upward when the orchestrator usage strip disappears.

The site page opens with the peer route table: destination, subnets, an
enabled or disabled pill, and a per-peer Enable or Disable button. There is no
separate route submenu. It uses the `lan_subnets` and `disabled_peers` states
from the site entities. If the hub does not report them, the page shows "not
reported" and assumes routes are enabled.

When a site reports `cert_status=changed`, a red banner appears above the site
header with a Re-pin certificate button. The button queues `cert.pin` without a
fingerprint; the agent fetches the console's current certificate and pins it.

Every action has a specific verb: Add, Edit, Sync now, View config, Delete,
Manage, Change, Pin, Apply. Each action opens a dedicated form page with
labeled fields and hints. When an action is opened from a site page, the site
is preselected and the site selector is hidden; the form shows the site name
instead. Destructive actions show a warning banner and require a confirmation
checkbox. Commands appear in the history immediately with `pending`, then
update to `delivered`, `succeeded` or `failed` after the agent polls.

Site selectors come from the last report's `site` entities. For `site.delete`,
the form requires the selected site name to be typed before the Delete button
enables, and the orchestrator also rejects a mismatched name before queueing.

When an agent advertises `settings.get` and `settings.set`, the deployment page
shows **Device settings**. The page queues `settings.get` once, then renders the
returned catalog with the same modules, fields, help text, choices and advanced
sections as the device's local console. Applying queues `settings.set` with only
the fields that changed; a blank secret keeps the stored value. Save and restart
posts the result before restarting the unit. The snapshot is held in memory with
the command result, so a restart of the orchestrator asks the agent to load it
again.

A deployment page also renders **Models** for `diy-inference`, `diy-key` and
`diy-port`. The `diy-inference` editor selects the shared host models. On
key and port deployments each shared-capable feature selects **Shared inference**
or **Local** first. Shared inference chooses a registered `diy-inference`
deployment that advertises an HTTP(S) base URL through `instance.address`;
only registered inference deployments are offered. The host's loaded model is
managed on that host, not selected per client. The fallback selector is
explicit: wait for shared inference, or use the local model. Model changes are
submitted as one `settings.set` command with restart, and the model keys are
omitted from the generic Device settings form to keep one editing surface.

Commands are queued for the enrolled agent and run on that agent's host. The
orchestrator never executes them locally. The diy-sdwan `site.create` action
adds a site to the enrolled hub's inventory, not a new daemon on the
orchestrator host.

## Limitations

- No approval workflow. An authenticated admin can queue a destructive command
  with a confirmation flag.
- No command persistence. A restart drops the queue and history; the audit log
  keeps the event metadata.
- No per-action RBAC. Any admin can run any action the agent advertises.
- No orchestrator-side retry after the lease is exhausted. The admin must queue
  the action again.
- The agent is trusted to honour its capability list and preconditions.
- `host.deploy` and `host.undeploy` are Linux/systemd only and currently support
  diy-port, diy-key and diy-sdwan. They run the installer as root, so the
  orchestrator and its TLS path are part of the host's trusted computing base.
  The macOS agent supports monitoring and `host.update` but not integration
  deploy or uninstall.
- `host.deploy` uses a 30-minute delivery lease because dependency installation
  can exceed the normal 60-second lease.
