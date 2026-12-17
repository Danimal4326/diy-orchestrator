# Hosts and host agent

**Hosts** records machines running the `diy-host` agent. A host agent can
install, reinstall and uninstall deployments for diy-port, diy-key and
diy-sdwan.

## Enroll a host

**Add host** issues a one-time enrollment token and one root command:

```sh
curl -fsSL https://orchestrator.example/install/diy-host.sh | \
  sudo sh -s -- --orchestrator https://orchestrator.example --token <token>
```

The installer writes `/etc/diy-host/env` at 0600, installs
`diy-host.service` on Linux or a launchd daemon on macOS, and starts it. The
agent has no flags. Its env file carries:

| Variable | Meaning |
| --- | --- |
| `DIY_HOST_ENDPOINT` | orchestrator base URL |
| `DIY_HOST_REPORT_KEY` | report key |
| `DIY_HOST_CONTROL_KEY` | control key |
| `DIY_HOST_INTERVAL` | report and control interval, default 5 seconds |
| `DIY_HOST_STATE_DIR` | agent state directory |
| `DIY_HOST_HOSTNAME` | optional reported name |
| `DIY_HOST_UUID` | optional stable host id; defaults to `/etc/machine-id` |
| `DIY_HOST_CA` | optional private CA bundle |
| `DIY_HOST_ALLOW_PLAINTEXT` | allow a non-loopback plaintext endpoint |

`DIY_HOST_CONFIG` selects a different config file. The report and control keys
are stripped before installers or the self-update exec, so child commands do not
inherit them.

The orchestrator serves Linux amd64, arm64 and armv7 and macOS amd64 and arm64
binaries with checksums. A `v*` tag publishes the same assets as a GitHub
release.

The agent reports CPU, memory, disk, temperature where available, load average,
OS facts and host role. A VM guest is detected through `systemd-detect-virt`,
DMI strings and the CPUID hypervisor flag. Hypervisor evidence comes from a
Proxmox `/etc/pve`, Xen dom0, a running libvirt socket, or an active QEMU,
VMware or VirtualBox process. The host list shows VM, Hypervisor, Nested
hypervisor or Bare metal. Hosts enrolled before this feature show no role until
their agent is updated.

The host installer and agent refuse to fetch binaries or installers from an
`http://` orchestrator that is not on loopback, because the checksum comes from
the same server. On a trusted lab network add `--allow-plaintext` to the
installer; it writes `DIY_HOST_ALLOW_PLAINTEXT=1`. For a private orchestrator CA
pass `--ca /path/to/ca.pem`; the agent forwards the path to integration
installers. The agent validates `project_id` and instance names, refuses a
truncated download, and runs only one diy-sdwan hub per host.

## Retry now

The agent retries at its configured interval even after failures, by default
every 5 seconds, with no growing backoff. To skip the wait:

```sh
sudo diy-host retry
```

It writes a retry flag that the running agent consumes within a second. The flag
holds no secret.

## Deployment lifecycle

The host page can install a diy-port, diy-key or diy-sdwan deployment, reinstall
it with new keys, uninstall its unit and show its command history. The console
is required for diy-port, optional for diy-key and not used for diy-sdwan.

A reinstall issues new keys and revokes the old ones only after the command is
queued, so a failed retry leaves the running deployment connected. A diy-key
reinstall keeps the instance's own `DIYKEY_*` lines in `diykey.env`, and
uninstall removes only the orchestrator lines. diy-key needs `git`, Python 3
with venv support and systemd; PostgreSQL/pgvector and optional models remain
separate. diy-sdwan is installed as a full WireGuard hub with `-manage-hub-wg`,
needs `git`, Go, `wg`/`wg-quick` and systemd, and serves a password-protected web
UI on `127.0.0.1:8080`. Its generated password is written to
`/etc/sdwand/web-password` at 0600. Hub firewall enforcement stays off.

Integration deploy and uninstall are Linux/systemd only. The macOS agent
supports monitoring and self-update.
