# Research and validation notes

## Starting point

The deployment constraint was an existing HTTPS Caddy gateway with only TCP 443 publicly exposed. An outbound WSS reverse tunnel fits that constraint; the example port 8443 in upstream documentation is not a protocol requirement.

The server repository explicitly mentioned a separate real client. That lead was initially missed, and a standalone agent was implemented and tested first. A later check of the same author's repositories located the real client. The lesson is twofold:

1. Follow explicit references to companion repositories before assuming something is missing.
2. Discovering existing software does not invalidate independently useful code, tests or design choices. Compare implementations and reuse evidence rather than discard the work.

Portweave carries forward that agent, its test baseline, and a new independently authored gateway. The public repository contains no private deployment notes, hostnames, SSH details or credentials.

## References and scope

Reviewed snapshots:

- [Original plugin](https://github.com/wjzhangq/caddy-ws-tunnel-plugin/tree/eab80ea101786a9d9d0345535accdd0fcbc8b632)
- [Original agent](https://github.com/wjzhangq/caddy-ws-tunnel-client/tree/165e6a6dff612038ee572df826007a57fd68f0b7)
- coder/websocket v1.8.15 behavior and documentation
- Caddy v2.11.4 and smux v1.5.57

These are observations about specific revisions, not claims about later fixes or the author's other software. Both source and documentation were consulted; this is not a formal clean-room development claim. No upstream implementation files are included or relicensed.

## Comparison: what we learned

| Concern | Original approach observed | Portweave decision |
|---|---|---|
| Public ingress | Configurable WSS endpoint | Keep WSS/443 and existing Caddy routing |
| Targets | Trust server-supplied target addresses | Require local target mappings; intersect authorized IDs |
| Telemetry | Periodic agent stats | Adopt counters and gateway snapshots |
| Dial timeout | Atomic server-configured value | Adopt dynamic updates, bounded by local limit |
| Retry policy | Separate control/data retry intervals | Keep jittered retry; further tuning remains open |
| HMAC | Client signs optional hello fields | Do not claim security without server-side verification |
| Control loss | Original agent cancels all data workers | Preserve healthy lanes while session survives |
| Protocol maintenance | Separate mirrored structs | One shared protocol package |
| Verification | Reviewed agent snapshot has no Go test files | Maintain protocol, WSS, Caddy and fault tests |

## Reproduced control-read timeout issue

At the reviewed agent revision, `control.go` reads using a context timeout of half the advertised heartbeat and treats expiry as a recoverable polling event. In coder/websocket, an expired read context closes the connection. The next read cannot recover that same WebSocket.

A local test endpoint advertised a 1-second heartbeat and scheduled its first application ping after 1 second. Running the unchanged original agent produced a reconnect at approximately 0.5 seconds with:

```text
control read: failed to get reader: use of closed network connection
```

This was reproduced, not inferred solely from a comment. Portweave instead treats liveness expiry as a failed connection and uses a dedicated control reader, with independent telemetry scheduling. Its idle-heartbeat regression test stays connected across several full heartbeat intervals.

## Other observations, not all separately reproduced

At the reviewed snapshots:

- Agent defaults its node name from the first eight key characters, but the server authenticates explicit node + key. Always specify the configured node.
- Control disconnect cancels original agent data workers, so the server's grace preservation cannot be fully used by that agent.
- Original reload processing updates ports and dial timeout, but not live channel count.
- Original drain handling does not enforce the advertised deadline and does not reset its draining flag on reconnect.
- Pong timestamp replacement mixes seconds with server nanosecond timestamps, making RTT statistics unreliable.
- JSON authentication-error classification does not cover every WebSocket policy-close authentication path.
- A reverse_proxy transport still needs a configured upstream entry. A transport alone, with no upstream, can return “no upstreams available”. Portweave initially documented a placeholder, then removed that user-facing requirement: `reverse_proxy edge:8080 { transport portweave }` now reads the logical node/port directly from Caddy's upstream. Explicit fixed-target configuration remains supported and tested.

These observations motivate tests and design changes, not a wholesale dismissal of the original projects.

## Evidence and limitations

Before the monorepo: the standalone agent passed a local real-Caddy + original-plugin HTTP round trip with two data channels. The original agent compiled and passed vet, but reported no Go test files. No production server was modified during investigation.

The monorepo suite covers:

- binary protocol framing and buffered payload preservation;
- TLS/WSS, large request bodies and concurrent relay;
- idle control heartbeat and agent telemetry;
- control reconnection with preserved session/data streams;
- grace expiry and stale session replacement;
- data-channel reconnection;
- per-lane capacity, queue expiry, cancellation and exactly-once slot release;
- channel growth/shrink, port revocation;
- drain while a request runs, heartbeat during drain, deadline abort;
- authentication/session rejection;
- Caddyfile parsing and real Caddy single-listener reverse proxy, including offline 503, inferred logical targets and both legacy fixed-target forms;
- header fuzz seeds; a longer fuzz run is separate from ordinary go test.

Android/arm64 cannot run Go's race detector or fuzzing engine (ordinary fuzz seeds still run as tests). The initial Ubuntu CI run [46226865613](https://github.com/nexw/portweave/actions/runs/46226865613) passed formatting, module verification, vet, the complete race-enabled test suite and an agent build. CI additionally schedules a 10-second header-decoder fuzz run. Inspect the latest CI results rather than assuming configuration equals a passing run. No production load benchmark, extended outage soak or independent security audit has yet been completed.
