# Architecture

diy-orchestrator is the control plane above the device daemons. It keeps the Go
domain packages instead of forcing device-side `core/` and `protocol/` roles into
a server.

## Roles

| Path | Responsibility |
|---|---|
| `cmd/diyorchestrator/` | Server entry point and flags |
| `cmd/diy-host/` | Host agent entry point |
| `cmd/diy-*-plugin/` | Integration plugin entry points |
| `internal/info/` | `diy.info/v1` report types and validation |
| `internal/store/` | Projects, keys, reports, samples, persistence and audit |
| `internal/control/` | Typed action catalogue and command queue |
| `internal/web/` | Ingest, admin API, pages, auth, CSRF and rate limits |
| `internal/hostagent/` | Host enrollment, deployment and updates |
| `internal/authn/`, `internal/oidcauth/`, `internal/websession/` | Local users, OIDC and sessions |
| `internal/apikey/`, `internal/enroll/` | Report keys and one-time enrollment tokens |
| `internal/integrationprefs/`, `internal/modules/`, `internal/uiview/` | Integration state and UI composition |
| `internal/alerts/`, `internal/notify/`, `internal/protect/` | Alerts, notifications and Protect data |
| `integrations/` | Device integrations, installers and manifests |

`deploy/` holds the systemd units, container assets and examples. `docs/` holds
the published guides.

## Boundaries

The server does not emulate a device. It receives reports, stores state, issues
keys and queues typed actions. Device-specific knowledge lives in
`integrations/` and in each device repository, not in `internal/`.

Installers and manifests are the integration contract. They write the project
prefix for each device, for example `DIYPORT_ORCHESTRATOR_*`,
`DIYSDWAN_ORCHESTRATOR_*` and `DIYKEY_ORCHESTRATOR_*`.

The `internal/web` package is the HTTP boundary; `internal/store` and
`internal/control` do not import it. The host agent is a separate command and
shares the API contract rather than the server internals.
