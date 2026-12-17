# diy-orchestrator: report keys and a fleet view for the diy-* daemons

<div align="center">

<a href="LICENSE"><img src="https://img.shields.io/github/license/hutchx86/diy-orchestrator" alt="License"></a>
<a href="../../actions/workflows/ci.yml"><img src="https://github.com/hutchx86/diy-orchestrator/actions/workflows/ci.yml/badge.svg" alt="CI"></a>

**A small Go service that issues a report key per project and renders the
latest monitoring report pushed by each `diy-*` device.**

</div>

> [!WARNING]
> This service issues credentials and tells root agents what to install. Run it
> behind TLS or a trusted reverse proxy. Plaintext HTTP serves only loopback,
> private, link-local and CGNAT clients; `DIY_ORCH_ALLOW_PLAINTEXT=1` belongs
> only on a trusted lab network. Store issued keys in the project's secret
> store, never in a repository or a world-readable file.

> [!NOTE]
> Not affiliated with Ubiquiti Inc. No vendor firmware or binaries are
> distributed here. Built with AI assistance under human review. See
> [Legal](#legal).

## Quick start

```sh
go build -o diyorchestrator ./cmd/diyorchestrator
./scripts/build-integrations.sh ../build/dev-integrations
cat > .env <<'EOF'
DIY_ORCH_LISTEN=127.0.0.1:8095
DIY_ORCH_PUBLIC_URL=http://127.0.0.1:8095
DIY_ORCH_PROTOCOL=http
DIY_ORCH_INTEGRATION_DIR=../build/dev-integrations
DIY_ORCH_MOCK=1
EOF
chmod 0600 .env
./diyorchestrator
```

Open `http://127.0.0.1:8095/`. Mock mode seeds four synthetic deployments in a
temporary state directory. The first visit asks for the one-time setup code
printed in the log. For a real deployment, open **Deployments**, choose **New
deployment**, then pick quick, manual or import. The full walkthrough is in
[docs/tutorials/first-deployment.md](docs/tutorials/first-deployment.md).

## At a glance

|  |  |
| --- | --- |
| **What** | Issues per-project report keys and receives monitoring reports pushed by `diy-*` daemons |
| **Hardware** | Any Linux host; the reporting devices run on their own boards |
| **Interface** | HTTPS JSON. `POST /api/v1/report` for projects, an admin API for humans, OIDC via Authentik |
| **Language** | Go |
| **Status** | Push monitoring plus a typed control channel. diy-port, diy-key and diy-sdwan report and accept commands; host-managed install covers diy-port, diy-key and diy-sdwan |
| **License** | AGPL-3.0-or-later |

## How it works

The orchestrator does not poll devices. Agents push monitoring reports and, for
control, poll the orchestrator for queued commands. An administrator creates a
project and receives the report endpoint and a 256-bit report key, shown once.
The project posts a `diy.info/v1` report with that key. The orchestrator
authenticates it, binds it to the project kind, validates it, stores the latest
report and renders it in the overview.

A stale or missing report marks the card, but the last good report is kept. A
revoked key stops on the next request. Security events and rejected reports are
audited; accepted high-volume reports are not. See
[docs/reference/api.md](docs/reference/api.md) for the wire contract and
[docs/reference/control-plane.md](docs/reference/control-plane.md) for the
command channel.

## Features

- **Per-project keys**: 256 bits, shown once, stored as an HMAC-SHA256 digest
  under a server pepper.
- **Key lifecycle**: 90-day default expiry, five active keys per project,
  immediate revocation and one-write rotation.
- **Kind binding**: a project created as `diy-key` cannot accept a `diy-port`
  report.
- **Access control**: local users and groups, Authentik OIDC provisioning, and
  per-project view, edit and decommission grants with an optional deploy bit.
- **Typed control channel**: the agent polls a fixed action catalog, executes
  one action and posts the result. No inbound connection and no free-form
  command strings.
- **Host-managed deployment**: a host agent installs, reinstalls and uninstalls
  diy-port, diy-key and diy-sdwan deployments, then reports host usage and role.
- **Integrations as data and sidecars**: manifests load without Go changes;
  optional view code runs in separate plugin processes. See
  [docs/reference/integrations.md](docs/reference/integrations.md).
- **Protect names**: an optional per-project Protect key adds camera names to
  the deployment and the daemon's own UI.
- **Stale-safe view**: the last good report survives a failed or stopped
  project, with its age shown.
- **Alerts and webhooks**: active issues are tracked and lifecycle events can
  be posted to an operator URL.
- **JSON admin API**: create and list projects, and add, rotate and revoke keys.

## Requirements

- Go 1.26 or newer to build. `go.mod` selects a newer toolchain when the host
  compiler is older.
- An Authentik application with an explicit signing key selected for OIDC.
  Blank signing keys can produce tokens the verifier rejects.
- TLS or a TLS-terminating reverse proxy for anything beyond a trusted private
  network.
- A writable state directory for the registry, reports, pepper, session key,
  users, alerts and audit log.

## Repository layout

```
cmd/diyorchestrator/   entry point, config loader and posture checks
cmd/diy-host/          host agent and `diy-host retry`
cmd/diy-*-plugin/      integration sidecars for diy-port, diy-key, diy-sdwan
integrations/          registry, manifests and plugin protocol
internal/apikey/       key generation, HMAC digest and constant-time verify
internal/control/      typed action catalog and command queue
internal/hostagent/    host agent implementation
internal/store/        projects, keys, reports, samples, persistence and audit
internal/web/          ingest, admin API, pages, auth, CSRF and rate limits
internal/authn/        local users, groups, sessions and OIDC provisioning
internal/oidcauth/     Authentik OIDC relying party
internal/info/         diy.info/v1 types and validation
docs/                  published documentation; start at docs/README.md
deploy/                systemd units, container assets and examples
.github/workflows/     CI and release
```

Full documentation: [docs/README.md](docs/README.md).

## Install / Usage

Build and install:

```sh
go build -o diyorchestrator ./cmd/diyorchestrator
install -m 0755 diyorchestrator /usr/local/bin/diyorchestrator
```

Create the env file, then start under systemd:

```sh
cat > /etc/diy-orchestrator/env <<'EOF'
DIY_ORCH_LISTEN=127.0.0.1:8095
DIY_ORCH_PUBLIC_URL=http://127.0.0.1:8095
DIY_ORCH_PROTOCOL=http
DIY_ORCH_STATE_DIR=/var/lib/diy-orchestrator
EOF
chmod 0600 /etc/diy-orchestrator/env
systemctl enable --now diyorchestrator
```

The first start logs a one-time setup code. Open `/auth/setup`, enter it and
create the local administrator. Accounts, grants and OIDC mapping are in
[docs/how-to/access-control.md](docs/how-to/access-control.md). Host enrollment
and lifecycle are in [docs/how-to/hosts.md](docs/how-to/hosts.md).

Production TLS and the Caddy example are in
[docs/how-to/tls.md](docs/how-to/tls.md). Backup and restore are in
[docs/how-to/backup-restore.md](docs/how-to/backup-restore.md).

## Configuration

The binary has no flags; it reads the file named by `DIY_ORCH_CONFIG`, then
`./.env`, then `/etc/diy-orchestrator/env`. A loaded file is authoritative.
The full environment table, aliases, precedence and state-file list are in
[docs/reference/configuration.md](docs/reference/configuration.md).

## Verification

```sh
gofmt -l .            # must print nothing
go vet ./...
go test ./...
go build ./...
```

A live smoke test without a device:

```sh
cat > /tmp/orchestrator.env <<'EOF'
DIY_ORCH_LISTEN=127.0.0.1:8095
DIY_ORCH_PUBLIC_URL=http://127.0.0.1:8095
DIY_ORCH_PROTOCOL=http
DIY_ORCH_MOCK=1
EOF
DIY_ORCH_CONFIG=/tmp/orchestrator.env ./diyorchestrator &
curl -fsS http://127.0.0.1:8095/healthz
```

`/api/v1/fleet` needs an admin session, so sign in before calling it.

## Roadmap / known limitations

- diy-port, diy-key and diy-sdwan implement the reporter and control client.
  diy-switch and diy-phone do not.
- Host-managed provisioning supports diy-port, diy-key and diy-sdwan on
  Linux/systemd; macOS supports monitoring and self-update only.
- Commands and their history are in memory only. A restart drops the queue.
- A user with edit access can queue any advertised action; destructive actions
  require confirmation.
- Keys renew in place while active but do not rotate automatically.
- More design constraints are in
  [docs/explanation/limitations.md](docs/explanation/limitations.md).

<details>
<summary><b>Troubleshooting</b></summary>

Common startup, 401, CSRF, plaintext, login-limit, public-URL and pepper
failures are covered in
[docs/how-to/troubleshooting.md](docs/how-to/troubleshooting.md).

</details>

<a name="legal"></a>

<details>
<summary><b>Legal</b></summary>

This project is not affiliated with, endorsed by, or sponsored by Ubiquiti Inc.
UniFi, UniFi Protect and related names are trademarks of their respective
owners. No vendor firmware, binaries or proprietary code are distributed here.
The software talks to hardware and software the operator owns or administers.

</details>

<details>
<summary><b>Disclaimer</b></summary>

This software is provided as-is, without warranty of any kind, express or
implied. The authors are not liable for any damage, data loss, network outage or
other harm arising from its use. Review the code and test on a spare host before
running it against production hardware.

</details>

## Security

See [SECURITY.md](SECURITY.md) for supported versions, private reporting and
scope. The API and control-plane security rules are in
[docs/reference/api.md](docs/reference/api.md) and
[docs/reference/control-plane.md](docs/reference/control-plane.md).

## License

AGPL-3.0-or-later. See [LICENSE](LICENSE).
