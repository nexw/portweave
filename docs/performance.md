# Performance and keeping it lightweight

Portweave is a reverse tunnel for private HTTP services. [hikyaku](https://github.com/SukkaW/hikyaku) is a forward multiplexing proxy with a different transport and workload. Some design principles overlap; that does not make their protocols, guarantees or benchmark results interchangeable.

This comparison is based on the hikyaku README and protocol in the locally reviewed snapshot. It is not a benchmark or an audit of every hikyaku implementation claim. No hikyaku implementation code is incorporated here.

For a focused carrier/handshake analysis, see [HTTP/2 and 0-RTT evaluation](transport-evaluation.md), including a reproducible synthetic latency probe. It distinguishes measured current behavior from proposed changes and does not claim an HTTP/2 benchmark.

## What is already shared in spirit?

| Principle | Portweave today |
|---|---|
| Warm connection pool | Fixed persistent WSS/smux lanes established before business requests; no new TLS/WebSocket handshake per request |
| Multiplexing | Many independent request streams reuse those lanes |
| Load-aware selection | Gateway picks the least-active healthy lane; not RTT-aware |
| Health and reconnection | Control heartbeats, smux keepalive and independent data reconnects |
| Fault containment | Control reconnect preserves healthy lanes while the node session survives |
| Graceful drain | Stops new work and lets active requests finish within a deadline |

A warm pool avoids connection setup for a request on an existing lane. It is **not initial-connection 0-RTT** or TLS early data. Similarly, graceful protocol drain is not a guarantee of seamless Caddy reload.

## What is not implemented?

- **Latency-aware lane selection:** active stream count is currently the only load score. A low-load but slow lane may still receive new requests.
- **Slow-path escape:** automatic lane replacement based on sustained degradation is not implemented. Reconnecting a disconnected lane is a different operation.
- **Adaptive keepalive:** intervals are configured, not traffic-adaptive.
- **Transparent migration/replay:** broken lanes can terminate active requests. The surviving-session grace window does not resume streams after a broken TCP connection, or make replaying a non-idempotent HTTP request safe.
- **Guaranteed outage tolerance:** a short interruption may be survived if TCP and timers permit, but there is no fixed-duration outage-resume guarantee.
- **Custom encrypted record sizing and initial 0-RTT:** Portweave uses standard TLS/WebSocket; it does not add its own encrypted carrier protocol.
- **Forward-proxy DNS optimization and UDP relay:** these are outside the private-HTTP-service goal.

## Which ideas are worth borrowing next?

Only add complexity when a measured failure or latency profile justifies it:

1. **Retry hygiene:** reset backoff after a genuinely healthy period, keep jitter, and consider distinct control/data retry scales. Avoid reconnect storms during flapping.
2. **Slow-lane measurement:** first reproduce a single degraded lane among healthy lanes. Track tail latency, throughput and in-flight failures before adding scheduling rules.
3. **Optional lightweight RTT scoring:** if measurements show benefit, use low-frequency per-lane WebSocket ping samples and a smoothed score alongside active streams. Samples must measure individual lanes, not a node's unrelated control RTT. Fall back to the current scheduler when samples are unavailable.
4. **Conservative slow-path rotation:** first stop choosing a degraded lane for new work; replacing it must not casually destroy active traffic. Prove behavior under load before making it automatic.

These are directions, not features advertised as present. The default should stay simple, deterministic and compatible with the existing wire format. No new scheduler, probe goroutines or dependencies are added merely to match a feature list.

## What not to borrow by default

Do not add a custom encryption layer on top of WSS, speculative request replay, arbitrary stream migration, a forward-proxy DNS subsystem or dynamic autoscaling without a clear use case. Each expands protocol/state/security obligations substantially.

Go's standard TLS/TCP stack already provides transport behavior. We should not rename standard-library defaults as proprietary acceleration features. We should not claim hikyaku-like speeds without comparable measurements.

## A useful evaluation plan

Compare the current least-active pool against any proposed scheduler with the same lane count and payloads:

- stable low-latency and high-RTT paths;
- one slow lane among otherwise healthy lanes;
- a large transfer alongside small requests;
- short disconnects, repeated flapping and idle mobile connections;
- steady concurrency and brief bursts.

Measure p50/p95/p99 latency, throughput, CPU, allocations, resident memory, idle traffic, reconnect count and interrupted in-flight requests. A change must improve the target scenario without an unreasonable idle or resource penalty. This benchmark suite has not yet been implemented; the current tests establish correctness and failure behavior, not comparative acceleration claims.
