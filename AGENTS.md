# AGENTS.md

Guidance for coding agents working in this repository. Read `README.md` and
`docs/reference/api.md` first; this file covers how to change the code.

## Build and verify

`go.mod` selects Go 1.26 or newer. The host may have an older system compiler,
so the first command can download a toolchain. An offline cache may require
`GOTOOLCHAIN=go1.26.11`.

    gofmt -l .            # must print nothing
    go vet ./...
    go test ./...
    go build ./...

Run the real commands before claiming a change works, and report the exact
command and result.

Live smoke test, no device required:

    cat > /tmp/orchestrator.env <<'EOF'
    DIY_ORCH_LISTEN=127.0.0.1:8095
    DIY_ORCH_PUBLIC_URL=http://127.0.0.1:8095
    DIY_ORCH_PROTOCOL=http
    DIY_ORCH_MOCK=1
    EOF
    DIY_ORCH_CONFIG=/tmp/orchestrator.env ./diyorchestrator &
    curl -fsS http://127.0.0.1:8095/healthz
    curl -fsS http://127.0.0.1:8095/api/v1/fleet

## Layout

- `cmd/diyorchestrator/`: config loader, posture checks, startup.
- `integrations/`: the integration contract and one package per built-in
  integration (`diykey`, `diyport`, `diysdwan`, `diyswitch`, `diyphone`).
  Metadata, action catalogs, installers, site and camera views live there.
  `integrations/manifests` is the production catalog; `integrations/builtin` remains for tests and sidecars.
- `integrations/spec/`: manifest loader for drop-in integrations. The contract
  is `docs/reference/integrations.md`; a sample lives in `examples/integrations/`.
- `internal/apikey/`: key format, generation, HMAC digest, constant-time verify.
- `internal/control/`: typed action catalog and the in-memory command queue.
- `internal/store/`: project registry, key lifecycle, reports, atomic
  persistence, audit.
- `internal/web/`: ingest, admin API, pages, CSRF, rate limits, headers.
- `internal/oidcauth/`: Authentik OIDC relying party.
- `internal/websession/`: signed session cookie.
- `internal/info/`: the `diy.info/v1` types and validation.
- `internal/demo/`: synthetic projects for `DIY_ORCH_MOCK`.
- `deploy/`: systemd unit, container files, example report and environment.
- `docs/reference/api.md`: the public contract. Keep it in step with the handlers.

## Security invariants

Do not weaken these without an explicit maintainer decision:

- Report keys are 256-bit `crypto/rand` values. Only an HMAC-SHA256 digest is
  stored. Compare in constant time.
- The plaintext key is returned once and never logged, persisted, or echoed by
  a later response.
- Ingest errors are generic. A 401 must not reveal whether a key ID exists.
- Every state-changing admin request is CSRF-checked. JSON requests use
  `X-CSRF-Token`; HTML forms use the `csrf` field.
- The OIDC session cookie is `HttpOnly`, `SameSite=Lax`, and `Secure` under TLS.
  The CSRF cookie is `HttpOnly` and `SameSite=Strict`.
- There is no no-auth mode; the local administrator login is always required.
  A non-loopback listen needs `DIY_ORCH_PUBLIC_URL`. Plaintext serves only
  loopback, private, link-local and CGNAT peers unless
  `DIY_ORCH_ALLOW_PLAINTEXT=1` is set.
- Report bodies are capped at 256 KiB and rate-limited per key.
- Control uses a separate `control:execute` key. A report key must not fetch or
  complete commands.
- Control actions come from the fixed catalog. Never add a shell-string action.
  The agent re-checks local preconditions.
- Destructive actions require `confirm:true` in the API and a checkbox in the
  UI.
- Command parameters and results stay in memory. Secret parameters are
  redacted in every admin response and never reach the audit log.
- Only one command per project is in flight. The lease and bounded retries
  provide at-least-once delivery; the agent deduplicates by command ID.
- State files are `0600` in a `0700` directory, written atomically.
- The audit log never contains a token or a digest.
- Keys renew their expiry in place when they are within the renewal window. The
  renewal path must not change the key value or scopes. Record `key_renewed` in
  the audit log.

## Contract discipline

- `diy.info/v1` is shared with the reporting daemons. Adding a field is
  compatible. Removing or renaming a field, changing a unit's meaning, or
  changing an endpoint needs a new schema value.
- This service is a push receiver. Do not add a poller or a write path without
  a new contract and a maintainer decision.
- If `kind` is set on a project, reports of another kind are rejected.

## Code

- Smallest correct change. Match the surrounding style; leave unrelated lines
  alone.
- Comments explain why, not what. No commented-out code, banner art, or author
  tags.
- Handle errors at boundaries and fail loudly. Never swallow an error or add a
  silent fallback. Validate a report before storing it.
- Prefer the standard library. `go-oidc`, `oauth2` and `modernc.org/sqlite` are the non-stdlib
  runtime dependencies; justify anything new.
- Add a regression test for every fix.

## Boundaries

- Never commit a real report key, pepper, session key, client secret, state
  file or audit log.
- Do not make a public bind the default.
- Do not push, force-push, or rewrite published history unless the maintainer
  asks.

## Writing

- No em dashes (U+2014) and no en dash ranges. Use a comma, colon, full stop,
  parentheses, or "to".
- Plain, specific prose. No filler, no "not just X, but Y" constructions, no
  closing summary.
- Commit messages: imperative subject under 72 characters; body explains why.
  No emoji.

## AI assistance

AI-assisted changes are allowed. The author is responsible for reviewing and
testing them. Disclose material AI assistance in the PR description; do not add
generated-by trailers unless the maintainer asks.
