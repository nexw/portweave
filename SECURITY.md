# Security

Portweave is an early-stage project with no independent security audit. There is no production support or patch-window guarantee yet.

Please do not publish live keys, internal addresses or exploit details in a public issue. Use GitHub's private vulnerability reporting on this repository if enabled. If it is unavailable, open a minimal issue asking the maintainer for a private reporting channel, without disclosing sensitive details.

Use WSS with verified certificates, per-node high-entropy keys, explicit local target mappings, application-level authentication, and a non-public Caddy admin API. Read docs/provenance.md for the trust model and known limitations.
