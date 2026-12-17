# Production TLS

Keep the app on loopback and let a reverse proxy terminate TLS. In the config
file:

```
DIY_ORCH_LISTEN=127.0.0.1:8095
DIY_ORCH_PUBLIC_URL=https://orchestrator.example.com
DIY_ORCH_PROTOCOL=proxy
DIY_ORCH_TRUSTED_PROXIES=127.0.0.1/32
DIY_ORCH_STATE_DIR=/var/lib/diy-orchestrator
```

`deploy/caddy/Caddyfile.example` is a minimal Caddy front end. Set the OIDC
redirect URL to the HTTPS callback and add host agents with the HTTPS endpoint.
The proxy must overwrite `X-Forwarded-For`, not append to a client-supplied
value. The orchestrator trusts forwarding headers only from the CIDRs in
`DIY_ORCH_TRUSTED_PROXIES` and walks `X-Forwarded-For` from the right, so only
hops appended by those proxies are skipped.

For built-in TLS instead of a proxy:

```
DIY_ORCH_LISTEN=0.0.0.0:443
DIY_ORCH_PUBLIC_URL=https://orchestrator.example.com
DIY_ORCH_PROTOCOL=https
DIY_ORCH_TLS_CERT=/etc/diy-orchestrator/tls/fullchain.pem
DIY_ORCH_TLS_KEY=/etc/diy-orchestrator/tls/privkey.pem
```

Keep the state directory on persistent storage and back it up before changing
the certificate or proxy.
