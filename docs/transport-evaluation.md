# HTTP/2 and 0-RTT: where would they help?

## Scope and conclusion

This evaluates the **gateway ↔ agent carrier**, not browser HTTP/2 ingress or an h2c backend. The agent is the network initiator even though business requests flow from Caddy back toward it.

HTTP/2 transport is technically possible, but it is not an ALPN toggle for the current WebSocket implementation. Replacing the carrier alone does not remove another application round trip on an already established Portweave lane. For a normally persistent agent, cold/recovery handshakes are a more plausible optimization target than steady-state “0-RTT”. No HTTP/2 carrier implementation or comparative throughput benchmark is included in this evaluation.

## Three different HTTP/2 designs

### 1. WebSocket over HTTP/2, keeping smux

RFC 8441 uses Extended CONNECT, `:protocol = websocket`, and negotiated `SETTINGS_ENABLE_CONNECT_PROTOCOL`. It is not the HTTP/1.1 `Connection: Upgrade` / `101` exchange.

The reviewed `coder/websocket v1.8.15` dialer sends an HTTP GET upgrade and requires status 101. Its server side requires the corresponding upgrade headers. Consequently the current Portweave dependency path cannot be converted to RFC 8441 merely by enabling HTTP/2 in Caddy. A compatible handshake/stream implementation is needed at both endpoints, along with intermediary compatibility tests.

The resulting layers would be:

```text
TCP → TLS → HTTP/2 → WebSocket → smux → HTTP/1.1 payload
```

Advantages could include sharing a TCP/TLS connection among WebSockets and amortizing connection setup. But business multiplexing already exists in smux; h2 adds another framing/flow-control layer. Its HPACK compression applies to the carrier's HTTP headers, not HTTP/1.1 headers inside opaque smux payloads.

### 2. HTTP/2 duplex tunnel streams, keeping smux

A properly implemented h2 CONNECT or explicitly flushed duplex request stream can carry a lane's byte stream without WebSocket framing:

```text
TCP → TLS → HTTP/2 tunnel stream → smux → HTTP/1.1 payload
```

This can be prototyped without full RFC 8441 WebSocket support, but requires its own tunnel endpoint contract, duplex handling, authorization and shutdown semantics. It still duplicates multiplexing/flow-control roles.

If the default control + four data lanes share one h2 connection, TCP/TLS connection count could fall from **5 to 1**. This does not imply a fivefold latency or CPU improvement: current data connections are opened in parallel, and memory, flow-control state and keepalive costs would need measurement.

A shared TCP connection also becomes one congestion/loss domain. Packet loss can stall every h2 stream; HTTP/2 does not remove TCP head-of-line blocking. Current independent data TCP connections have separate loss recovery and congestion state, though they can still share the same underlying bottleneck. Maintaining multiple h2 connections restores some isolation but reduces the connection-count advantage.

### 3. Replace smux with native HTTP/2 streams

This is a protocol redesign, not removal of a redundant import. HTTP/2 does not allow the HTTP server to originate arbitrary client-bound CONNECT requests. The agent is the h2 client, so a reverse-tunnel design needs agent-preopened stream capacity or another mechanism for assigning business requests to client-initiated streams. Server push is not a general reverse CONNECT facility.

If each business request first tells the agent to create a new h2 stream, waiting for the command and new stream to return can add a round trip. Pre-opening streams avoids that wait but introduces pool/refill and lifecycle state. Existing smux already permits the gateway to open an application stream directly on an established lane.

## What “0-RTT” means here

### Warm request setup: already no application ACK wait

The current path is:

```text
Gateway: reserve lane → smux SYN → port header → HTTP bytes
Agent: accept stream → parse ID → dial authorized local target → forward
```

`smux.OpenStream` writes its opening frame; it does not wait for an agent application acknowledgement. The port header is followed by the HTTP bytes without waiting for a separate dial-success response. Successful warm requests therefore do not pay an extra carrier setup RTT before sending their data.

This is optimistic stream setup on an authenticated warm connection, **not** TLS 0-RTT early data. Queueing, backpressure, local TCP setup, backend work and response transit still cost time. Avoiding an ACK also means local target failures are observed through stream failure rather than a dedicated early status response.

### TLS early data: only connection resumption, not first contact

TLS 1.3 early data requires previously established resumption state and server acceptance. It does not eliminate the first connection's handshake. TLS resumption without early data can reduce cryptographic work without eliminating TLS 1.3's handshake RTT.

The reviewed Go `crypto/tls` path exposes early-data support for QUIC, not a switch enabling early application data on the current TCP WSS path. Using another TLS stack or switching to QUIC would introduce different security, implementation and deployment requirements. QUIC also needs UDP reachability.

HTTP early data is replayable. Credentials, control replacement and business POST requests cannot be assumed safe merely because they are encrypted. RFC 8470 defines the HTTP early-data/retry considerations; accepting replayable mutations without a deliberate policy is not an optimization.

### hikyaku-style PSK early data is a different mechanism

The reviewed hikyaku protocol permits its custom encrypted carrier hello and initial stream data in the same first flight, using an already configured pre-shared key. That does not require a previous TLS session ticket, so the TLS-resumption restriction above must not be generalized to every protocol called “0-RTT”. TCP establishment still costs time, and server replay checks remain necessary.

Portweave's WSS entrance still requires TLS and the WebSocket opening handshake before that byte stream exists. Embedding a PSK protocol inside WSS would not erase those outer handshakes; replacing WSS/TLS with a raw custom carrier would change the Caddy integration and its security model. On already-warm Portweave lanes, optimistic stream setup already avoids a separate application ACK, so a PSK carrier's first-flight advantage does not translate into another saved RTT for each existing-lane request.

## Handshake model

For new TCP connections using TLS 1.3, no DNS delay, no TLS retry, no packet loss, and no reconnect backoff:

```text
control: TCP (~1R) + TLS (~1R) + WS upgrade (~1R) + hello/welcome (~1R)
data:    TCP (~1R) + TLS (~1R) + WS upgrade (~1R) + hello/welcome (~1R)
```

The control session is needed before data handshakes. The data lanes then open in parallel, so the rough **agent-side all-lanes-ready** model is `8R`, not `4R × number of lanes`. The server can consider a lane attachable somewhat earlier than the agent logs completion. Certificates, scheduling, DNS, retries and network behavior can change the result.

This suggests an alternative to true TLS 0-RTT: a future version could authenticate inside the existing TLS-protected upgrade request and send welcome/config immediately after accepting it. If safely specified, eliminating the separate hello exchange in both phases could save roughly **2R** on a full cold establishment. This is a model for a proposed protocol change, not an implemented optimization or a measured result. Credentials would require proper sensitive-header treatment and legacy interoperability.

A 2R saving would be approximately 40 ms at 20 ms RTT, 200 ms at 100 ms RTT, or 600 ms at 300 ms RTT. It applies to establishing/reestablishing the tunnel, not every request over that tunnel. One data-lane reconnect only has the data phase, and a control-only reconnect can preserve healthy data lanes.

## Reproducible propagation-delay experiment

Run:

```sh
go run ./tools/latencyprobe
```

The probe starts a local HTTP backend, a TLS 1.3 gateway and the actual Portweave agent with four lanes. A local byte relay schedules each chunk for delivery after half the selected RTT in each direction, preserving order without serially adding a fresh sleep per frame. Because the proxy's local TCP endpoint ACKs locally, the dialer additionally inserts one RTT per new agent socket as an explicit TCP-establishment model.

**Limitations:** not kernel packet-level WAN emulation; no simulated loss, bandwidth cap, congestion window, ACK dynamics, path asymmetry or DNS delay. The measurements are a sanity check of round-trip structure, not production performance or an HTTP/2 comparison.

One Android/arm64 Go 1.27.1 run, using the Portweave data path from `42ac1ed`, produced:

| Modeled RTT | All four agent lanes ready | Warm HTTP p50 | Warm min–max |
|---:|---:|---:|---:|
| 20 ms | 191.837 ms | 23.464 ms | 23.151–24.524 ms |
| 100 ms | 843.750 ms | 104.571 ms | 103.783–105.393 ms |
| 300 ms | 2438.072 ms | 304.318 ms | 303.621–305.898 ms |

Each warm row is seven sequential tiny HTTP requests after a discarded warm-up request. The small sample and synthetic environment do not establish real-world percentiles. It does show behavior consistent with roughly `8R + local overhead` cold and `R + local/backend overhead` warm, rather than warm requests paying an additional handshake RTT.

## Priorities for a lightweight implementation

1. Keep warm data lanes available and avoid cascading disconnects.
2. Measure reconnect backoff separately from transport handshake time; a seconds-scale retry delay can dwarf a saved RTT.
3. If cold/recovery time matters, evaluate a bounded TLS session cache (cryptographic-work savings, not by itself a TLS 1.3 RTT saving) and safe handshake fusion before adopting another carrier protocol.
4. Prototype h2 only for a demonstrated need: connection-count constraints, a particular intermediary, or measured resource savings. Compare against the existing pool under loss as well as on a clean path.
5. Do not enable business early-data replay or promise stream resumption without the required protocol and security work.

For steady-state HTTP requests, neither wrapping the existing lane in h2 nor adding TLS early data offers another carrier-handshake RTT to remove. Any throughput/CPU/tail-latency gain must be measured rather than inferred from the HTTP version number.

## Sources

- [RFC 8441: Bootstrapping WebSockets with HTTP/2](https://www.rfc-editor.org/rfc/rfc8441.html), especially Sections 3–5.
- [RFC 9113: HTTP/2](https://www.rfc-editor.org/rfc/rfc9113.html), stream state/creation and TCP head-of-line limitations.
- [RFC 8470: Using Early Data in HTTP](https://www.rfc-editor.org/rfc/rfc8470.html), replay and retry policy.
- [Go crypto/tls](https://pkg.go.dev/crypto/tls), `Config.ClientSessionCache`, `SessionState.EarlyData`, and QUIC early-data APIs; checked against local Go 1.27.1 source.
- [coder/websocket v1.8.15 dialer](https://github.com/coder/websocket/blob/v1.8.15/dial.go), GET/Upgrade and 101 handshake checks.
- Portweave `client/client.go`, `tunnel/gateway.go`, `tunnel/websocket.go`; smux v1.5.57 `Session.OpenStream`.
