# Configuration and deployment

## Logical upstreams

The recommended Caddy configuration uses the normal upstream address as a tunnel target:

```caddyfile
app.example.com {
    reverse_proxy edge:8080 {
        transport portweave
    }
}
```

`edge` is a configured node name, and `8080` is an authorized port ID. The transport resolves only through the tunnel registry, never through DNS or a direct TCP connection. No dummy domain or extra proxy directive is needed. The public request's Host header is preserved.

Caddy still requires at least one upstream. Do not use a bare `reverse_proxy { transport portweave }` with no target. Use explicit numeric ports, and prefer DNS-compatible ASCII names for nodes used as upstream hosts (Caddy/HTTP address parsing applies).

Multiple logical upstreams can use Caddy's normal request-level selection. This is distinct from Portweave's least-active **data-lane** selection inside a node. It is not support for multiple agents sharing one node identity.

### Transport options

```caddyfile
reverse_proxy edge:8080 {
    transport portweave {
        response_header_timeout 30s
    }
    flush_interval -1
}
```

`response_header_timeout` defaults to 0 (no transport-level response-header deadline). Choose an appropriate timeout for your application. Streaming and application WebSocket compatibility need their own workload tests; `flush_interval -1` does not guarantee every streaming behavior.

The original fixed-target forms remain supported:

```caddyfile
reverse_proxy edge:8080 {
    transport portweave edge:8080
}
```

Or specify `node edge` and `port 8080` inside the transport block. In fixed-target mode these fields take precedence over the upstream address; all upstreams in that handler route to that fixed target. Do not combine fixed-target mode with multiple different logical upstreams expecting load balancing.

## Node configuration

```caddyfile
tunnel.example.com {
    route /portweave {
        portweave {
            node edge {
                key {$PORTWEAVE_KEY}
                channels 4
                max_streams_per_conn 256
                heartbeat 15s
                queue_timeout 5s
                dial_timeout 10s
                port 8080
                port 9090 192.0.2.10:9090
            }
        }
    }
}
```

| Option | Default | Meaning |
|---|---|---|
| `key` | required | Per-node high-entropy shared credential |
| `port ID [ADDRESS]` | required | Authorized logical port; compatibility address defaults to `127.0.0.1:ID` |
| `channels` | 4 | Fixed data WebSocket count, range 1..64 |
| `max_streams_per_conn` | 256 | Maximum active streams per lane, range 1..4096 |
| `heartbeat` | 15s | Control heartbeat, minimum 100ms; disconnected-session grace is three intervals |
| `queue_timeout` | 5s | Capacity wait before a retryable failure |
| `dial_timeout` | 10s | Gateway stream-open/header timeout and recommended agent TCP dial timeout |

The agent always uses its own `-port` target addresses. The ID must exist in both server authorization and agent mappings. The server's address field is provided for wire compatibility and does not override Portweave agent targets. Agent total active streams are additionally capped at 4096.

Use the handler inside `route` to avoid Caddy directive-order requirements. Separate nodes must have distinct names and credentials. Run only one agent per node; a new control connection replaces the old one.

## Share an existing hostname

Add an exact-path handle to the existing site and keep the original fallback:

```caddyfile
example.com {
    handle /portweave {
        route {
            portweave {
                node edge {
                    key {$PORTWEAVE_KEY}
                    port 8080
                }
            }
        }
    }
    handle {
        root * /srv/www
        file_server
    }
}
```

Agent URL: `wss://example.com/portweave`. No separate tunnel hostname is required. Do not duplicate the site block or unnecessarily strip the path with `handle_path`.

## Agent flags

| Flag | Purpose |
|---|---|
| `-server` | WSS URL, normally using HTTPS's default port |
| `-node` | Explicit node name matching gateway config |
| `-key-file` | Protected key file; otherwise reads `PORTWEAVE_KEY` |
| `-port` | Required `ID=HOST:PORT` local mapping; repeatable |
| `-dial-timeout` | Handshake/header timeout and local TCP dial upper bound; default `10s` |
| `-ca-file` | Additional trusted CA PEM, without skipping TLS validation |
| `-allow-insecure-ws` | Explicit opt-in to plaintext WS for local tests only |

Server-supplied TCP dial timeouts cannot exceed the local agent upper bound. Keep keys out of query strings and public configs. Portweave has no plaintext key CLI argument or TLS-verification bypass flag.

Termux can build using `GOTOOLCHAIN=local go build ./cmd/portweave-agent`. No Android shared-storage access is needed.

## TLS and network deployment

WSS and business HTTPS requests can share the same Caddy listener. If the gateway only exposes TCP 443, use DNS-01 or directly reachable TLS-ALPN-01 certificate validation. To disable HTTP redirects and HTTP-01 challenges:

```caddyfile
{
    auto_https disable_redirects
    cert_issuer acme {
        disable_http_challenge
    }
}
```

Alternatively keep your existing DNS provider configuration. Disabling redirects alone does not disable all HTTP-01 challenge behavior. If another proxy/CDN terminates TLS, validate its WebSocket support, timeout policy and certificate-challenge behavior separately.

Rebuilding an existing Caddy must preserve its other modules and pinned versions. Validate a candidate binary and complete config, back up the current installation, then switch with a rollback plan. Add application access control where needed; the examples do not authenticate public business users.

## Lifecycle and management

The `tunnel.Gateway` Go API exposes `Status`, `Reconfigure` and `Drain`. There is no public management HTTP endpoint or Prometheus exporter.

- Reconfigure updates port authorization, capacity and channel count. Shrinking closes removed lanes, including their active streams.
- Port updates apply to new streams, not already-open connections.
- A Caddy reload creates a new registry and reconnects agents; it is not seamless protocol hot reload.
- Drain rejects new requests, keeps heartbeats alive, and waits for in-flight work or the deadline. Supervisors decide whether to restart an agent after drain.
- SIGINT/SIGTERM cancel immediately.
- Offline nodes and capacity timeout return 503. Other target/tunnel errors are handled by Caddy, generally as 502.

This is an HTTP/1.1 reverse proxy transport, not a public TCP/UDP port forwarder. Upstream HTTP keepalive is disabled, with one stream per request. See [design](design.md) and [security](provenance.md) for boundaries.
