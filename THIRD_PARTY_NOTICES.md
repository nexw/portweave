# Third-party notices

Portweave's MIT license applies to Portweave-owned code, not every dependency.

Primary direct dependencies:

| Dependency | Reviewed version | License |
|---|---|---|
| github.com/caddyserver/caddy/v2 | v2.11.4 | Apache-2.0 |
| github.com/coder/websocket | v1.8.15 | ISC |
| github.com/xtaci/smux | v1.5.57 | MIT |

These packages are consumed as Go modules, not copied implementation files. Their copyright notices, full license texts, notices and transitive dependencies' obligations remain applicable. Consult the original module distributions for authoritative terms.

The original `wjzhangq` plugin/agent inspired the architecture and wire interoperability. They are not module dependencies or vendored implementation code, and this document does not purport to assign them a license. See docs/provenance.md.

This repository initially publishes source, not prebuilt release bundles. Anyone distributing combined Caddy/agent binaries should include applicable third-party licenses and notices for all linked dependencies; this short index is not a complete binary-distribution notice bundle.
