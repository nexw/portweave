# Design decisions

## Constraints before mechanisms

The problem is publishing a private HTTP service through an existing Caddy HTTPS gateway. The public gateway must not require another open ingress port. The agent may only initiate outbound connections. Existing sites must continue working.

WSS on TCP 443 satisfies these constraints without inventing a new public listener. Caddy routes the upgrade by host/path and routes public HTTP requests through a custom transport. A single listener can do both.

## Why a monorepo?

The first investigation produced a standalone client. Discovering the author's separate client repository did not invalidate that implementation or its tests. Portweave keeps the useful work, adds an independently written server, and uses the comparison to improve both.

A shared `protocol` package prevents client/server schema and smux-default drift. `tunnel` does not depend on Caddy; the root package adapts it into Caddy modules. The CLI only depends on the client path, not the Caddy runtime.

```text
protocol ← client ← cmd/portweave-agent
    ↑
  tunnel ← Caddy adapter (root package)
```

Go module metadata includes Caddy's dependency graph; building the agent does not link the Caddy adapter. A future multi-module split can reduce module download overhead if this becomes a practical issue.

## Two parties authorize a target

The gateway authorizes numeric port IDs. The agent authorizes concrete addresses:

```text
usable IDs = gateway IDs ∩ local agent IDs
target address = agent's locally configured address
```

This differs from trusting every gateway-supplied address. A misconfigured or compromised gateway must not gain arbitrary LAN access. The tradeoff is an explicit local mapping per agent. This is intentional.

This does not protect the selected service from malicious requests by a gateway that already has routing authority. Add application authentication and run the agent with least privilege.

## Session-bound connection lifecycles

A control handshake establishes a node session; each data handshake carries that session and the node credential. Data channel IDs are bounded and unique within that session.

Control loss stops new server-side opens but does not immediately cancel healthy data lanes. The server keeps the session and in-flight streams for `3 × heartbeat`. Reconnecting within that window returns the same session. Expiry clears the session and closes old lanes. The agent preserves lanes only while the returned session is unchanged.

A Caddy configuration reload creates a new application registry, so it is not the same operation as a protocol-level config update. No seamless Caddy reload claim is made.

## Caddy-native targets

`reverse_proxy edge:8080 { transport portweave }` uses a normal Caddy upstream address as a logical node and port. The transport intercepts dialing before any DNS or TCP connection is attempted and resolves only through the gateway registry. This removes user-visible dummy addresses and avoids adding a second proxy directive or another data-plane layer.

The existing explicit `transport portweave edge:8080` form remains available. It intentionally pins the target regardless of upstream addresses, so it should not be mixed with multiple logical upstreams expecting different nodes. Caddy can select between different logical upstreams in inferred-target mode; Portweave independently selects lanes within each selected node.

## Capacity and timeouts

The gateway reserves a per-lane stream slot before opening it, selecting the least-active healthy lane. Full pools wait on change notifications, not polling. Queue expiry and offline nodes are retryable 503 conditions. Closing a wrapped stream releases a slot exactly once.

smux lacks context-aware OpenStream. A bounded caller can leave while a late OpenStream result is cleaned up by its owner. An underlying smux control write may outlive the caller until the library's own timeout/connection failure; this is a known limitation, not instantaneous cancellation.

Control heartbeat deadlines are liveness deadlines. A timeout ends that WebSocket and reconnects; it is never treated as a harmless read poll. A dedicated reader lets the client send telemetry while waiting without repeatedly expiring the read context.

The gateway can recommend a dial timeout, but cannot weaken the local agent's upper bound. Stream-header reads are bounded so a peer cannot hold a worker indefinitely without presenting a routing ID.

## Drain versus cancellation

Protocol drain rejects new traffic, keeps processing heartbeats and telemetry, and waits for active work or a bounded deadline. Shutdown signals cancel immediately. These are deliberately different contracts.

Shrinking a channel pool closes removed lanes, including any streams on them. Port updates apply to new streams; already-open streams keep their selected target. Neither operation promises connection migration.

## Observability and conservative scope

Agent counters include online lanes, active streams, bytes copied and local dial failures. Byte totals are added when a relay direction completes, so they are not a fine-grained live bandwidth meter. Gateway status exposes snapshots via a Go API, with no unauthenticated public status endpoint.

The current Caddy adapter is an HTTP/1.1 reverse proxy transport, not a generic TCP/UDP listener. HTTP keepalive is disabled to keep request/stream ownership simple. WebSocket application upgrades, SSE, extended streaming and arbitrary half-close protocols need dedicated compatibility coverage before stronger claims.

## Performance scope

Persistent multiplexed lanes, least-active selection and fault containment share useful principles with projects such as hikyaku. They are not equivalent to initial 0-RTT, RTT-aware scheduling, adaptive keepalive or stream migration. See [performance](performance.md) for the current feature boundary and a measurement-first approach to further optimization.

## Deliberate omissions

- No dynamic connection autoscaling; explicit capacity is easier to diagnose.
- No HMAC/replay-security claim while the server only implements TLS + key authentication.
- No public management endpoint, exporter, automatic release binaries or production-ready label yet.
- No inclusion of unlicensed upstream source. Ideas and interoperability requirements informed independently authored code.
