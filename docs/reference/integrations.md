# Drop-in integrations

The orchestrator can load an integration from a manifest without any Go code
change. The manifest describes the deployment type, actions, installer and
generic tables. The integration's agent still speaks the normal `diy.info/v1`
report and control protocol.

## Directory layout

Point the orchestrator at a directory with one subdirectory per integration:

    <integration-dir>/
      diy-demo/
        integration.json
        install.sh

Enable it with:

    DIY_ORCH_INTEGRATION_DIR=/path/to/integrations diyorchestrator

or through the supervisor:

    DIY_ORCH_INTEGRATION_DIR=/path/to/integrations scripts/live-supervisor.sh

The loader walks the directory for `integration.json`. A missing directory is
not an error. An invalid manifest is logged and skipped; the rest still load.
Two manifests with the same `kind` or `path` are rejected.

## Manifest

The current contract is `diy.orchestrator.integration/v1`.

    {
      "schema": "diy.orchestrator.integration/v1",
      "id": "diy-demo",
      "kind": "diy-demo",
      "path": "diy-demo",
      "name": "diy-demo",
      "category": "example",
      "mark": "DM",
      "class": "k-other",
      "summary": "Example manifest-only integration.",
      "requirements": "Nothing.",
      "dependencies": [],
      "min_version": "",
      "order": 100,
      "group_order": 100,
      "nav_nodes": ["deployments"],
      "primary_metric": "demo.value",
      "install": {
        "script": "install.sh",
        "script_name": "diy-demo.sh",
        "console": "ignored"
      },
      "actions": [],
      "entity": {"kind": "widget", "label": "Widgets"},
      "panels": []
    }

### Fields

| Field | Meaning |
| --- | --- |
| `schema` | Must be `diy.orchestrator.integration/v1`. |
| `kind` | Report kind. Required, `[a-z][a-z0-9-]*`. |
| `category` | Settings grouping, for example `ai`, `network`, `communication`, `management` or `example`. Defaults to `other`. |
| `path` | Setup URL segment. Defaults to `kind`. |
| `id` | Stable identifier. Defaults to `kind`. |
| `name`, `mark`, `class` | Deployment card and badge. `class` defaults to `k-other`. |
| `summary`, `requirements`, `guide_url` | Setup text. |
| `dependencies` | Host commands the orchestrator checks on `PATH` before enabling the integration. |
| `min_version` | Oldest orchestrator version that can load the manifest, as a dotted numeric version. |
| `order`, `group_order` | Catalog and deployment-group order. |
| `hidden` | Keep it out of the deployment catalog (for UI-only modules). |
| `nav_nodes` | Core nav keys this integration contributes, currently `deployments` and `hosts`. |
| `primary_metric` | Metric key used by the fleet sparkline. |
| `quick` | Offer the quick-install flow. |

### Install

`script` is resolved relative to the manifest and must stay inside the
integration directory. `script_name` is the `/install/<name>` route; it
defaults to `<id>.sh`. `console` is `ignored`, `optional` or `required`.
`parent` and `accel` say whether the installer accepts those options.

For host deployment, add:

    "install": {
      "script": "install.sh",
      "script_name": "diy-demo.sh",
      "host_installer": "/install/diy-demo.sh",
      "unit_pattern": "diy-demo-%s.service",
      "source_dir": "/opt/diy-demo",
      "interface": "",
      "single_instance": false,
      "result": {}
    }

`host_installer` must start with `/install/`. `unit_pattern` uses one `%s` for
the instance name, or no `%s` for a fixed unit. `result` is merged into the
`host.deploy` result.

### Actions

Actions use the same shape as the built-in catalog:

    {
      "name": "demo.ping",
      "group": "Demo",
      "label": "Ping",
      "description": "Ask the demo agent to return a value.",
      "destructive": false,
      "interruptive": false,
      "long_running": false,
      "secret_results": [],
      "fields": [
        {"name": "message", "label": "Message", "type": "text", "required": true}
      ]
    }

Field types are `text`, `number`, `bool`, `select`, `list` and `secret`.
`options_from` uses an entity kind, for example `site`.

The agent still executes the action. The orchestrator only queues it and
checks that the report advertised the action in `capabilities`.

### Generic panels

A manifest can render tables from reported entities without a template:

    "entity": {"kind": "widget", "label": "Widgets"},
    "panels": [
      {
        "title": "Widgets",
        "sub": "From the last report",
        "entity_kind": "widget",
        "columns": [
          {"label": "Name", "source": "name"},
          {"label": "Health", "source": "health"},
          {"label": "Status", "source": "state:status"},
          {"label": "Value", "source": "metric:value"}
        ]
      }
    ]

Column sources are `id`, `name`, `health`, `state:<key>` and `metric:<key>`.
Metrics use the same unit formatting as the core pages.

## Integration-to-integration dependencies

Two relationships are possible, and they should not be conflated:

- **Load prerequisite (hard).** The integration cannot work without another
  kind. That belongs in metadata and gates enabling, like the manifest
  dependency checks below.
- **Capability (optional).** Another kind makes a feature richer but is not
  needed for the integration's own report and control protocol.

`diy-host` is a capability, not a prerequisite. diy-port, diy-key and the rest
install and run without it. While `diy-host` is disabled, the deployment forms
hide the Host selector (quick, manual and import), deployment pages hide host
links and assignment, and a posted `host_id` is rejected. Quick install stays
available as a standalone command for another machine. Enabling `diy-host` in
Settings restores the host UI immediately; disabling it removes the UI and
answers host assignment with 404. The check is `Registry.Enabled("diy-host")`,
so a registry without the host module behaves the same way.

## Settings and rescan

Settings has an Integrations panel. Enabling or disabling a kind there takes
effect immediately: the nav, deployment catalog, routes and masking all follow
the registry. The choice is written to `<state-dir>/integrations.json`, so it
survives a restart.

`DIY_ORCH_DISABLE_INTEGRATIONS` only seeds that file
on the first run. Once the file exists it is authoritative and the flag is
ignored with a log line. Delete the file to seed again.

**Refresh** rescans `<integration-dir>` for new manifests and registers them
without a restart, including their installer route. Manifests that were edited
or removed are not reloaded; restart for those.

A manifest with `dependencies` or `min_version` is checked when the server
starts and when Refresh finds it. If a command is missing, or the running
orchestrator is older than `min_version`, the integration is registered but
blocked: it cannot be enabled, and Settings says what is missing. Install the
command or upgrade the binary, then restart. Refresh after installing changes
the message to say the restart is the only step left. A development build
reports version `dev` and satisfies every `min_version`; release builds should
stamp the real version with
`-ldflags "-X github.com/hutchx86/diy-orchestrator/internal/buildinfo.Version=1.2.3"`.

## Loading boundary

A manifest is registered when it loads. It is loaded unless disabled with
`DIY_ORCH_DISABLE_INTEGRATIONS=<kind>` on first run, or from Settings. Unknown kinds
receive `422 unknown_integration`; installed but unloaded kinds receive `503
integration_not_loaded` with `Retry-After`. See `docs/api.md`.

## Plugin sidecars

Custom view code does not have to be linked into the orchestrator. A manifest
may name a sidecar process that supplies the optional providers:

```json
"plugin": {
  "command": "diy-port-plugin",
  "args": [],
  "providers": ["entity_meta", "cameras", "inference"]
}
```

`command` is resolved relative to the manifest directory and may not escape it;
an absolute path is also accepted. `providers` is the capability list the core
exposes, one or more of `entity_meta`, `panels`, `sites`, `cameras`,
`inference`. Static metadata, actions and install data stay in the manifest, so
a disabled integration can be listed and toggled without starting any code.

The core starts the process only when the integration is enabled and installed.
Disabling it stops the process, and shutdown stops every sidecar. On Linux the
child also receives a parent-death signal, so a crashed orchestrator does not
leave adapters behind. A process that fails the handshake is not enabled; the
toggle reports the error and the plugin stays off. A crash is logged, later view
calls fail closed, and a restart re-launches the sidecar.

The wire contract is newline-delimited JSON-RPC over stdin/stdout, version
`diy.orchestrator.integration.plugin/v1`. The process answers `describe` with its
contract and provider list, then the view methods `entity_meta`, `panels`,
`sites`, `exposure`, `routes`, `cameras`, `apply_camera_names` and `inference`.
Each request carries a sanitized project snapshot: ID, name, kind, host ID, last
report time, report and last outage, never keys or history. The protocol is
language-neutral; a sidecar can be Python, Go, or anything else that reads and
writes JSON lines.

A Go adapter can use `integrations/plugin` directly:

```go
type handler struct{}

func (handler) Providers() []string { return []string{integrations.CapabilityEntityMeta} }
func (handler) EntityMeta(p plugin.Project) (string, int) { ... }

func main() {
    if err := plugin.Serve(handler{}, os.Stdin, os.Stdout); err != nil {
        log.Fatal(err)
    }
}
```

`examples/integrations/diy-plugin-demo` is a working manifest, and
`cmd/diy-plugin-demo` is its sidecar. Build the command, copy it next to the
manifest, and Refresh. The server binary does not link it.

Plugin code is trusted local code. It runs as the orchestrator user with the
same filesystem and network access; there is no sandbox yet. Only install
manifests and binaries you trust.

The seven built-in adapters ship as manifests in `integrations/manifests`.
diy-switch, diy-phone, diy-host and diy-inference are manifest-only. diy-port,
diy-key and diy-sdwan add sidecars (`cmd/diy-port-plugin`,
`cmd/diy-key-plugin`, `cmd/diy-sdwan-plugin`) for their custom views. Copy each
sidecar into its manifest directory and point `DIY_ORCH_INTEGRATION_DIR` at the
parent. The Go packages remain only as libraries for those sidecars and the
tests; neither the orchestrator server nor the host agent links them. The host
agent receives the install descriptor with each `host.deploy` command and
validates it before fetching the installer.

`diy-inference` has no installer in the orchestrator: it is a host service with
its own installers. Create a manual/import project for it, copy its report and
control keys into the daemon environment, and the daemon's own agent supplies
the `inference.restart` and `inference.reboot` actions.

## Limits

- The manifest path covers metadata, actions, installers and generic entity
  tables. Custom editors or non-generic visualisations belong in a plugin
  sidecar; the core keeps generic templates.
- The core stores generic projects, keys, reports, samples and commands. A
  manifest integration does not get its own table. If it needs one, it should
  own that schema in its own service.
- Manifests and plugin binaries are trusted local configuration. Signing and
  capability scoping are a later step.
- Refresh only adds new kinds. Edits to an already loaded manifest, and removals,
  need a restart.
