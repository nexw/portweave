# Wire protocol, version 1

This document describes the interoperability surface implemented by Portweave. It is an independently written description, not a copy of upstream documentation. The stream-header version is 1; smux currently defaults to **version 1**, which is a separate version namespace.

## Connections

All connections use the same WebSocket endpoint, normally `wss://HOST/portweave` on TCP 443. Application messages are **binary WebSocket messages**. Compression is disabled. Node secrets are sent only inside the TLS-protected connection, not URL parameters.

Control messages use a JSON envelope:

```json
{"type":"hello","payload":{"role":"control","node":"edge","key":"example-only"}}
```

Additional unknown JSON fields are ignored for forward compatibility. HMAC-related fields from other implementations are not verified; there is no claim of HMAC authentication or application-layer replay protection.

## Control handshake

Agent sends `hello` with `role=control`, `node`, and `key`. The server validates **both node and key**, then sends `welcome`:

```json
{
  "type": "welcome",
  "payload": {
    "session": "opaque-random-binding",
    "heartbeat": "15s",
    "channels": 4,
    "mux": {
      "version": 1,
      "keepalive_interval": "10s",
      "keepalive_timeout": "30s"
    },
    "config": {
      "ports": {"8080": "127.0.0.1:8080"},
      "channels": 4,
      "max_streams_per_conn": 256,
      "dial_timeout": "10s"
    }
  }
}
```

The initial config exists only inside welcome, not as a separate config message. Portweave's agent uses the intersection of server port IDs and local mappings; server-supplied addresses never override local addresses.

## Data handshake

For each channel ID in `[0, channels)`, the agent connects and sends:

```json
{"type":"hello","payload":{"role":"data","node":"edge","key":"example-only","session":"opaque-random-binding","channel_id":0}}
```

The server replies with `welcome` containing `channel_id`. Only after that reply do peers start smux on the binary WebSocket byte stream. The gateway uses smux server mode; the agent uses client mode. The gateway opens application streams, and the agent only accepts them.

Portweave rejects forged/expired sessions, unconfigured channel IDs, and data attachment while control is unavailable or draining. Replacement of the same channel ID closes the old lane. A single agent per node is required.

## Stream framing

Each gateway-opened smux stream starts with:

```text
1-byte stream-header version (= 1)
unsigned varint port ID (valid range 1..65535)
raw HTTP/1.1 bytes
```

The decoder must preserve bytes buffered past the header. The agent resolves the port ID using its local authorized mapping and copies traffic bidirectionally. Each request owns one stream; upstream HTTP keepalive is disabled.

## Control loop

- `ping`: payload includes `nonce` and/or `ts`. Reply `pong` with the original payload unchanged. Server timestamps use Unix nanoseconds.
- `stats`: agent snapshot fields are `channels`, `streams`, `bytes_in`, `bytes_out`, `local_dial_errors`.
- `reload_config`: same config schema; applies port authorization, channel count and max streams. `dial_timeout` is bounded by the local configured upper limit. Existing streams are not migrated.
- `drain`: `{"deadline":"30s"}`. Stop new work, continue control liveness, wait for active streams or the deadline, then exit. Agent deadline defaults to 30 seconds and is capped at 5 minutes.
- `bye`: control connection terminates. Network reconnection policy remains active unless the local process is cancelled or drained.
- Unknown message types are ignored. Authentication/session failures may use WebSocket policy-violation close status 1008 rather than a JSON error.

Gateway pings every heartbeat. A read liveness timeout is terminal for that connection. Agent-side control timeout is `3 × heartbeat`; data liveness is handled by smux. The gateway also expires disconnected sessions after `3 × heartbeat`.

## Compatibility scope

The wire format was checked against these revisions:

- server: `wjzhangq/caddy-ws-tunnel-plugin@eab80ea101786a9d9d0345535accdd0fcbc8b632`
- agent: `wjzhangq/caddy-ws-tunnel-client@165e6a6dff612038ee572df826007a57fd68f0b7`

The initial independently written agent was exercised against the original plugin before this monorepo was created. The Portweave pair is covered by its own integration suite. This is not a blanket guarantee about every upstream revision or the original agent's runtime behavior; see [research](research.md).
