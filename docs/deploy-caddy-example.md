# Reverse-proxy example (Caddy)

Vault Sync itself only speaks plain HTTP and binds to loopback (see
`docker-compose.yml`). A reverse proxy in front of it terminates TLS and is
the only thing exposed to the public internet.

```caddyfile
sync.example.com {
	reverse_proxy 127.0.0.1:8080
}
```

That's the whole config — Caddy provisions and renews the TLS certificate
automatically, and its `reverse_proxy` directive already sets `X-Forwarded-For`
(and `X-Forwarded-Proto`/`X-Forwarded-Host`) to the real client address by
default. No extra `header_up` line is needed.

Because Caddy is the only thing that can reach the server directly (it's
bound to `127.0.0.1`, per the compose file), the `X-Forwarded-For` header it
sets can be trusted. That makes it safe to also set:

```
SYNC_TRUST_PROXY_HEADERS=true
```

so the login/register brute-force throttles (`SYNC_LOGIN_MAX_ATTEMPTS`,
`SYNC_REGISTER_MAX_ATTEMPTS`) key on the real client IP instead of Caddy's
own loopback address. Only set this when you control the proxy and it sits
directly in front of the server as shown above — otherwise an internet
client could forge `X-Forwarded-For` itself and dodge the per-IP limit.

Don't forget `SYNC_COOKIE_SECURE=true` (already set in `docker-compose.yml`)
now that the site is served over HTTPS.
