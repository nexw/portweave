# Provenance, licensing and security boundaries

## Our license is not an upstream license

Portweave's independently authored code and documentation are MIT licensed. The original `wjzhangq/caddy-ws-tunnel-plugin` and `wjzhangq/caddy-ws-tunnel-client` repositories were reviewed for architecture and interoperability. At the reviewed revisions, no LICENSE file was found; a README statement alone is not a grant that this project relies on to relicense their code.

We therefore do not vendor those implementations, copy their implementation files into this tree, or distribute them under Portweave's MIT license. Acknowledgement is not a substitute for permission. The initial standalone agent and its independently written tests were retained; a new gateway and Caddy adapter were written here. Both original source behavior and public protocol descriptions informed that work, so “formal clean-room implementation” would be an inaccurate label.

Upstream protocol identifiers and interoperable data layouts are used for compatibility. The upstream projects remain separately owned, and their author has not endorsed Portweave. Direct dependencies are separately licensed, as noted in THIRD_PARTY_NOTICES.md and their module distributions.

Please do not contribute copied code from repositories lacking a suitable license. If adopting a substantial third-party implementation later, first obtain permission and preserve its notices and license boundaries.

## Security model

- The agent initiates WSS to the gateway; TLS verifies the gateway identity.
- A shared key authenticates node control and data handshakes. The gateway compares fixed-size key digests in constant time.
- A random server session binds data channels to the current node lifecycle. This is not an application request replay-prevention system.
- The gateway controls which port IDs may be requested; the agent controls the actual target addresses.
- Whoever controls the gateway can still send arbitrary HTTP requests to those explicitly authorized targets. Use service authentication, narrow mappings and OS-level least privilege.
- Keys must be high entropy, private per node, and supplied via protected files/environment, not URLs or public examples.
- An HTTP backend across a LAN segment is not encrypted merely because the outer tunnel is WSS. Prefer loopback or a trusted network; target-side TLS is not currently configurable in the Caddy transport.
- No public status/admin endpoint is added. Caddy's existing admin API should remain non-public.
- HTTP routing and TLS termination do not create a generic public database/SSH listener.

## Known operational limits

A new control connection replaces the old one for the same node; a gateway holding that key has authority over that node. There is no same-node multi-agent load balancer. Automatic agent restarts after a completed drain are the supervisor's responsibility. Configuration reload, channel shrink and network failure may terminate in-flight work; retries must respect application idempotency.

Please report security issues without publishing credentials or private service information. See SECURITY.md.
